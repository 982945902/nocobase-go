package logging

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/term"
)

type journalPolicy struct {
	maxPart, maxTotal int64
	retention         time.Duration
	retentionOnly     bool
}

type journalSegment struct {
	date string
	part int
}

type journalDirectory struct {
	mu          sync.Mutex
	refs        int
	segments    map[string]journalSegment
	lastCleanup time.Time
}

var journalDirectories = struct {
	sync.Mutex
	directories map[string]*journalDirectory
}{directories: make(map[string]*journalDirectory)}

func acquireJournal(path string) *journalDirectory {
	journalDirectories.Lock()
	defer journalDirectories.Unlock()
	journal := journalDirectories.directories[path]
	if journal == nil {
		journal = &journalDirectory{segments: make(map[string]journalSegment)}
		journalDirectories.directories[path] = journal
	}
	journal.refs++
	return journal
}

func releaseJournal(path string, journal *journalDirectory) {
	journalDirectories.Lock()
	defer journalDirectories.Unlock()
	journal.refs--
	if journal.refs == 0 {
		delete(journalDirectories.directories, path)
	}
}

func (j *journalDirectory) write(directory, name string, now time.Time, line []byte, policy journalPolicy) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("log destination must be a directory")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()

	date := now.UTC().Format("2006-01-02")
	prefix := name + "." + date + "."
	segment := j.segments[name]
	rotated := segment.date != date
	if rotated {
		segment = journalSegment{date: date}
		entries, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			suffix, ok := strings.CutPrefix(entry.Name(), prefix)
			if !ok || !entry.Type().IsRegular() {
				continue
			}
			if suffix, ok := strings.CutSuffix(suffix, ".log"); ok {
				if part, err := strconv.ParseUint(suffix, 10, 31); err == nil {
					segment.part = max(segment.part, int(part))
				}
			}
		}
	}
	var filename string
	for {
		filename = fmt.Sprintf("%s%06d.log", prefix, segment.part)
		info, err := root.Lstat(filename)
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("log destination must be a regular file")
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil && info.Size() != 0 && info.Size() > policy.maxPart-int64(len(line)) {
			segment.part++
			rotated = true
			continue
		}
		if err := appendJournal(root, filename, info, line); err != nil {
			return err
		}
		break
	}
	j.segments[name] = segment
	if rotated || now.Sub(j.lastCleanup) > time.Minute {
		j.lastCleanup = now
		return pruneJournals(root, filename, now, policy)
	}
	return nil
}

func appendJournal(root *os.Root, filename string, existing fs.FileInfo, line []byte) error {
	flags := os.O_WRONLY | os.O_APPEND
	if existing == nil {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := openJournal(root, filename, flags)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || (existing != nil && !os.SameFile(current, existing)) {
		return fmt.Errorf("log destination must be the expected regular file")
	}
	_, err = file.Write(line)
	return err
}

var journalFilename = regexp.MustCompile(`^[a-zA-Z0-9_.-]+\.(?:log(?:\.\d+)?|stderr)$`)

type journalFile struct {
	name     string
	size     int64
	modified time.Time
}

func pruneJournals(root *os.Root, preserve string, now time.Time, policy journalPolicy) error {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	files := make([]journalFile, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !journalFilename.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		total += info.Size()
		files = append(files, journalFile{entry.Name(), info.Size(), info.ModTime()})
	}
	slices.SortFunc(files, func(a, b journalFile) int {
		if order := a.modified.Compare(b.modified); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	expiry := now.Add(-policy.retention)
	for _, file := range files {
		if file.name == preserve || (!file.modified.Before(expiry) && (policy.retentionOnly || total <= policy.maxTotal)) {
			continue
		}
		if err := root.Remove(file.name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		total -= file.size
	}
	return nil
}

func consoleColor(configured *bool, stream io.Writer) bool {
	if configured != nil {
		return *configured
	}
	if forced, ok := os.LookupEnv("FORCE_COLOR"); ok {
		return forced != "0" && forced != "false"
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	fd, ok := stream.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(fd.Fd()))
}

var levelColors = map[string][2]string{
	"trace": {"\x1b[90m", "\x1b[39m"}, "debug": {"\x1b[34m", "\x1b[39m"},
	"info": {"\x1b[32m", "\x1b[39m"}, "warn": {"\x1b[33m", "\x1b[39m"},
	"error": {"\x1b[31m", "\x1b[39m"}, "fatal": {"\x1b[41m\x1b[37m", "\x1b[39m\x1b[49m"},
}

func terminalText(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, value)
}

func prettyEntry(entry map[string]any, at time.Time, level levelSpec, color bool) []byte {
	name, _ := entry["logger"].(string)
	if name == "" {
		name = defaultLogger
	}
	scope := name
	if app, ok := entry["appId"].(string); ok && app != "" {
		scope = app + "/" + name
	}
	label := terminalText(strings.ToUpper(level.name))
	if palette, ok := levelColors[level.name]; color && ok {
		label = palette[0] + label + palette[1]
	}
	message, _ := entry["msg"].(string)
	var output strings.Builder
	fmt.Fprintf(&output, "%s %s [%s] %s", at.Local().Format("15:04:05.000"), label, terminalText(scope), terminalText(message))
	if duration, ok := entry["durationMs"].(int64); ok {
		fmt.Fprintf(&output, " %dms", duration)
	}
	fields := make([]string, 0, len(entry))
	for key := range entry {
		switch key {
		case "time", "level", "msg", "logger", "err", "pid", "hostname", "service", "appId", "runtimeId", "deploymentId", "durationMs":
			continue
		case "app":
			if app, ok := entry[key].(string); ok && app == entry["appId"] {
				continue
			}
		case "req", "res", "requestId":
			if name == "request" && level.name == "info" {
				continue
			}
		}
		fields = append(fields, key)
	}
	slices.Sort(fields)
	for _, key := range fields {
		if data, err := json.Marshal(entry[key]); err == nil {
			fmt.Fprintf(&output, " %s=%s", terminalText(key), data)
		}
	}
	if details := entry["err"]; details != nil {
		if data, err := json.MarshalIndent(details, "", "  "); err == nil {
			fmt.Fprintf(&output, "\n%s", data)
		}
	}
	output.WriteByte('\n')
	return []byte(output.String())
}
