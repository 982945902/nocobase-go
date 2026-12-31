package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultRetentionDays = 180

var auditFilename = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.jsonl$`)

type fileOptions struct {
	path      string
	limit     int64
	retention time.Duration
}

func parseFileOptions(values map[string]any) (fileOptions, error) {
	options := fileOptions{limit: 50 * 1024 * 1024, retention: defaultRetentionDays * 24 * time.Hour}
	for name, value := range values {
		if name == "path" {
			options.path, _ = value.(string)
			continue
		}
		var number float64
		switch value := value.(type) {
		case json.Number:
			number, _ = value.Float64()
		case float64:
			number = value
		case int:
			number = float64(value)
		}
		if number <= 0 || math.IsNaN(number) || math.IsInf(number, 0) {
			return fileOptions{}, errors.New("audit file options require positive finite values")
		}
		switch name {
		case "maxFileSizeMB":
			options.limit = int64(max(1, min(number*1024*1024, float64(1<<62))))
		case "retentionDays":
			options.retention = time.Duration(min(number*float64(24*time.Hour), float64(1<<62)))
		default:
			return fileOptions{}, errors.New("unknown audit file option")
		}
	}
	if strings.ContainsRune(options.path, 0) || strings.HasSuffix(options.path, `/`) || strings.HasSuffix(options.path, `\`) || !auditFilename.MatchString(filepath.Base(options.path)) {
		return fileOptions{}, errors.New("invalid audit JSONL filename")
	}
	if !filepath.IsAbs(options.path) && !filepath.IsLocal(options.path) {
		return fileOptions{}, errors.New("relative audit paths must stay inside application storage")
	}
	return options, nil
}

func fileDriver() Driver {
	outputs := &fileOutputs{byPath: make(map[string]*fileOutput)}
	return Driver{Name: "file", CreateTransport: func(values map[string]any, ctx TransportContext) (Receiver, error) {
		options, err := parseFileOptions(values)
		if err != nil {
			return nil, err
		}
		root, directory, err := openAuditDirectory(ctx.StorageDir, filepath.Dir(options.path), filepath.IsAbs(options.path))
		if err != nil {
			// Leave the receiver active so a temporarily unavailable destination can recover.
			ctx.Report("Could not open or rotate audit files.")
			return &fileReceiver{options: options, host: ctx, outputs: outputs, gate: make(chan struct{}, 1)}, nil
		}
		return attachFileOutput(options, ctx, outputs, root, directory), nil
	}}
}

// File destinations share policies and serialization when they resolve to the
// same directory and filename within an application.
type fileOutput struct {
	root       *os.Root
	pattern    *regexp.Regexp
	base       string
	gate       chan struct{}
	limit      int64
	retention  time.Duration
	cleaned    time.Time
	date       string
	segment    int
	appendable bool
	users      int
}

type fileReceiver struct {
	options fileOptions
	host    TransportContext
	outputs *fileOutputs
	output  *fileOutput
	gate    chan struct{}
	key     string
	closed  bool
}

// The driver map is used by startup preparation and concurrently by recovery
// and shutdown. Each receiver gates accesses to its own output pointer.
type fileOutputs struct {
	mu     sync.Mutex
	byPath map[string]*fileOutput
}

func attachFileOutput(options fileOptions, host TransportContext, outputs *fileOutputs, root *os.Root, directory string) *fileReceiver {
	base := filepath.Base(options.path)
	key := filepath.Join(directory, base)
	outputs.mu.Lock()
	defer outputs.mu.Unlock()
	output := outputs.byPath[key]
	if output == nil {
		stem := strings.TrimSuffix(base, ".jsonl")
		output = &fileOutput{root: root, base: stem, gate: make(chan struct{}, 1), limit: options.limit, retention: options.retention,
			pattern: regexp.MustCompile(`^` + regexp.QuoteMeta(stem) + `\.(\d{4}-\d{2}-\d{2})\.(\d{6})\.jsonl$`)}
		outputs.byPath[key] = output
	} else {
		_ = root.Close()
		output.gate <- struct{}{}
		output.limit = min(output.limit, options.limit)
		output.retention = max(output.retention, options.retention)
		<-output.gate
	}
	output.users++
	return &fileReceiver{options: options, host: host, outputs: outputs, output: output, key: key, gate: make(chan struct{}, 1)}
}

func openAuditDirectory(storage, parent string, absolute bool) (*os.Root, string, error) {
	if absolute {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return nil, "", err
		}
	} else {
		if err := os.MkdirAll(storage, 0o700); err != nil {
			return nil, "", err
		}
		root, err := os.OpenRoot(storage)
		if err != nil {
			return nil, "", err
		}
		defer root.Close()
		if err := root.MkdirAll(parent, 0o700); err != nil {
			return nil, "", err
		}
		bounded, err := root.OpenRoot(parent)
		if err != nil {
			return nil, "", err
		}
		directory, err := filepath.EvalSymlinks(bounded.Name())
		if err != nil {
			bounded.Close()
			return nil, "", err
		}
		return bounded, directory, nil
	}
	directory, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(directory)
	return root, directory, err
}

func (r *fileReceiver) Write(ctx context.Context, event Event) error {
	select {
	case r.gate <- struct{}{}:
		defer func() { <-r.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if r.closed {
		return fs.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.output == nil {
		root, directory, err := openAuditDirectory(r.host.StorageDir, filepath.Dir(r.options.path), filepath.IsAbs(r.options.path))
		if err != nil {
			return err
		}
		ready := attachFileOutput(r.options, r.host, r.outputs, root, directory)
		r.output, r.key = ready.output, ready.key
	}
	return r.output.write(ctx, event, r.host.Report)
}

func (r *fileReceiver) Close() error {
	r.gate <- struct{}{}
	defer func() { <-r.gate }()
	r.closed = true
	if r.output == nil {
		return nil
	}
	r.outputs.mu.Lock()
	defer r.outputs.mu.Unlock()
	output := r.output
	r.output = nil
	output.users--
	if output.users == 0 {
		delete(r.outputs.byPath, r.key)
		return output.root.Close()
	}
	return nil
}

func (o *fileOutput) write(ctx context.Context, event Event, report func(string)) error {
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	select {
	case o.gate <- struct{}{}:
		defer func() { <-o.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)
	if day != o.date {
		entries, err := fs.ReadDir(o.root.FS(), ".")
		if err != nil {
			return err
		}
		highest := -1
		for _, entry := range entries {
			if match := o.pattern.FindStringSubmatch(entry.Name()); match != nil && match[1] == day {
				index, _ := strconv.Atoi(match[2])
				highest = max(highest, index)
			}
		}
		o.appendable = o.date == "" && highest >= 0
		o.segment = highest
		o.date = day
		if !o.appendable {
			o.segment++
		}
	}
	for o.segment <= 999999 {
		name := fmt.Sprintf("%s.%s.%06d.jsonl", o.base, day, o.segment)
		file, err := o.openSegment(name, report)
		if o.appendable && errors.Is(err, fs.ErrNotExist) {
			o.appendable = false
			continue
		}
		if errors.Is(err, fs.ErrExist) {
			o.segment++
			o.appendable = false
			continue
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			file.Close()
			return err
		}
		_, writeErr := file.Write(line)
		err = errors.Join(writeErr, file.Close())
		o.appendable = err == nil
		if err != nil {
			o.segment++
		}
		o.clean(now, report)
		return err
	}
	return errors.New("audit segment sequence exhausted")
}

func (o *fileOutput) openSegment(name string, report func(string)) (*os.File, error) {
	if !o.appendable {
		return o.root.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
	}
	before, err := o.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !privateAuditFile(before) {
		return nil, errors.New("audit segment must be a private regular file")
	}
	if before.Size() >= o.limit {
		return nil, fs.ErrExist
	}
	file, err := o.root.OpenFile(name, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(before, after) || !privateAuditFile(after) || !privateAuditHandle(file) {
		file.Close()
		return nil, errors.New("audit segment changed while opening")
	}
	if after.Size() > 0 {
		var tail [1]byte
		if _, err := file.ReadAt(tail[:], after.Size()-1); err != nil || tail[0] != '\n' {
			file.Close()
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			report("Audit file ends with an incomplete line.")
			return nil, fs.ErrExist
		}
	}
	return file, nil
}

func (o *fileOutput) clean(now time.Time, report func(string)) {
	if now.Sub(o.cleaned) < time.Hour && now.Day() == o.cleaned.Day() {
		return
	}
	o.cleaned = now
	entries, err := fs.ReadDir(o.root.FS(), ".")
	if err != nil {
		report("Could not clean up audit files.")
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		match := o.pattern.FindStringSubmatch(name)
		if match == nil || match[1] == o.date {
			continue
		}
		if _, err := time.Parse(time.DateOnly, match[1]); err != nil {
			continue
		}
		info, err := o.root.Lstat(name)
		if err == nil && privateAuditFile(info) && now.Sub(info.ModTime()) > o.retention {
			file, openErr := o.root.Open(name)
			if openErr == nil {
				after, statErr := file.Stat()
				safe := statErr == nil && os.SameFile(info, after) && privateAuditHandle(file)
				file.Close()
				if safe {
					err = o.root.Remove(name)
				}
			} else {
				err = openErr
			}
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			report("Could not clean up audit files.")
		}
	}
}
