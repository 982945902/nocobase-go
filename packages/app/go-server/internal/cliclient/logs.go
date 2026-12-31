package cliclient

import (
	"archive/tar"
	"bufio"
	"container/heap"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const logArchiveLimit = 512 << 20
const isoMillis = "2006-01-02T15:04:05.000Z"

var logLevels = map[string]int{"trace": 10, "debug": 20, "info": 30, "warn": 40, "error": 50, "fatal": 60}

func (c *client) logsCommand(id string, args []string) int {
	name := commandName(id)
	var values, switches string
	if id == "logs:timeline" {
		values = "out level request-id"
	} else {
		values = "out level days since until runner"
		switches = "app-log request-log"
	}
	flags, pos, invalid := parseLocal(args, values, switches)
	if invalid != nil {
		return c.showError(name, invalid)
	}
	if c.flags.dry {
		return c.showError(name, usage("--dry-run is not supported."))
	}
	level := flags.get("level")
	if level != "" && logLevels[level] == 0 {
		return c.showError(name, usage("Unknown minimum log level"))
	}
	if id == "logs:timeline" {
		if len(pos) != 1 {
			return c.showError(name, usage("Expected a diagnostics archive."))
		}
		out := flags.get("out")
		if out == "" {
			out = pos[0] + ".timeline.jsonl"
		}
		out = c.localPath(out)
		entries, omitted, err := logsTimeline(c.localPath(pos[0]), out, level, flags.get("request-id"))
		if err != nil {
			return c.showError(name, usage("%s", err))
		}
		return c.localResult(id, map[string]any{"file": out, "entries": entries, "omitted": omitted}, fmt.Sprintf("Merged %d records into %s", entries, out))
	}
	if len(pos) != 0 || flags.get("out") == "" {
		return c.showError(name, usage("Expected --out <file>."))
	}
	input, err := logsExportInput(flags, time.Now())
	if err != nil {
		return c.showError(name, usage("%s", err))
	}
	return c.logsExport(id, c.localPath(flags.get("out")), input)
}

func logsExportInput(flags localFlags, now time.Time) (map[string]any, error) {
	since, until := flags.get("since"), flags.get("until")
	days := 1
	if raw := flags.get("days"); raw != "" {
		if since != "" || until != "" {
			return nil, errors.New("Use --days or --since/--until, not both")
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 3652425 {
			return nil, errors.New("Select a positive whole number of days")
		}
		days = n
	}
	if (since == "") != (until == "") {
		return nil, errors.New("--since and --until must be used together")
	}
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	first, last := today.AddDate(0, 0, 1-days), today
	if since != "" {
		var err error
		first, err = time.ParseInLocation("2006-01-02", since, loc)
		if err != nil {
			return nil, errors.New("Invalid calendar date (expected YYYY-MM-DD)")
		}
		last, err = time.ParseInLocation("2006-01-02", until, loc)
		if err != nil {
			return nil, errors.New("Invalid calendar date (expected YYYY-MM-DD)")
		}
	}
	if last.After(today) {
		return nil, errors.New("Future dates cannot be exported")
	}
	if first.After(last) {
		return nil, errors.New("The first date must not follow the last date")
	}
	exportID, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	zone := loc.String()
	if zone == "Local" {
		zone = os.Getenv("TZ")
		if zone == "" {
			if target, err := os.Readlink("/etc/localtime"); err == nil {
				_, zone, _ = strings.Cut(target, "zoneinfo/")
			}
		}
		if zone == "" {
			zone = "UTC"
		}
	}
	app, req := flags.get("app-log") != "", flags.get("request-log") != ""
	input := map[string]any{"exportId": exportID.String(), "timeZone": zone, "since": first.UTC().Format(isoMillis), "until": last.AddDate(0, 0, 1).UTC().Format(isoMillis), "appLog": app || !req, "requestLog": req || !app}
	if runners := flags["runner"]; len(runners) > 0 {
		input["runners"] = runners
	}
	if level := flags.get("level"); level != "" {
		input["level"] = level
	}
	return input, nil
}

type exportSource struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Bytes  *int64 `json:"bytes,omitempty"`
}

func (c *client) logsExport(id, out string, input map[string]any) int {
	name := commandName(id)
	session, invalid := c.currentSession()
	if invalid != nil {
		return c.showError(name, invalid)
	}
	if session == nil {
		return c.showError(name, fail("INVALID_USAGE", fmt.Sprintf("Not signed in. Run `%s login` first.", c.Bin), exitAuth))
	}
	swagger, _ := requestURL(session.server, serverPath(session.server, "/api/swagger"), false)
	document, invalid := c.jsonRequest(http.MethodGet, swagger, session.headers(), nil, true)
	if invalid != nil {
		return c.showError(name, invalid)
	}
	paths, _ := valueAt(document, "paths").(map[string]any)
	var route string
	for candidate, method := range paths {
		if textOf(valueAt(method, "post.operationId")) == "logsExport" {
			if route != "" {
				return c.showError(name, usage("Ambiguous logs export operation"))
			}
			route = candidate
		}
	}
	decoded, decodeErr := url.PathUnescape(route)
	if decodeErr != nil || !strings.HasPrefix(decoded, "/") || strings.ContainsAny(decoded, "\\?#\x00") || path.Clean(decoded) != decoded || decoded == "/" {
		return c.showError(name, usage("This server does not support logs export"))
	}
	if base := strings.TrimRight(session.server.EscapedPath(), "/"); base != "" && !strings.HasPrefix(route, base+"/") {
		route = serverPath(session.server, route)
	}
	target, invalid := requestURL(session.server, route, false)
	if invalid != nil {
		return c.showError(name, invalid)
	}
	headers := session.headers()
	headers.Set("Accept", "application/gzip")
	headers.Set("Content-Type", "application/json")
	res, done, invalid := c.send(http.MethodPost, target, headers, jsonReader(input), -1, 5*time.Minute, true, nil)
	if invalid != nil {
		return c.showError(name, invalid)
	}
	defer done()
	if res.StatusCode/100 != 2 {
		_, invalid = c.readResponse(res, false)
		return c.showError(name, invalid)
	}
	f, err := os.CreateTemp(filepath.Dir(out), ".logs-export-")
	if err != nil {
		return c.showError(name, downloadFailure(out, err))
	}
	defer os.Remove(f.Name())
	defer f.Close()
	size, err := io.Copy(f, io.LimitReader(res.Body, logArchiveLimit+1))
	if err == nil && size > logArchiveLimit {
		err = errors.New("Diagnostics archive exceeds 512 MiB")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	var sources []exportSource
	if err == nil {
		sources, err = logsManifest(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), out)
	}
	if err != nil {
		return c.showError(name, downloadFailure(out, err))
	}
	width := 12
	for _, s := range sources {
		width = max(width, len(s.Name))
	}
	var text strings.Builder
	for _, s := range sources {
		fmt.Fprintf(&text, "%-*s  %-11s", width, s.Name, s.Status)
		if s.Bytes != nil {
			fmt.Fprintf(&text, "%10s", logSize(*s.Bytes))
		}
		text.WriteByte('\n')
	}
	fmt.Fprintf(&text, "Saved %s (%s)", out, logSize(size))
	return c.localResult(id, map[string]any{"file": out, "bytes": size, "sources": sources}, text.String())
}

func logSize(size int64) string { return fmt.Sprintf("%.1f MB", float64(size)/(1024*1024)) }

func logsManifest(input io.Reader) ([]exportSource, error) {
	var sources []exportSource
	err := readLocalArchive(input, logArchiveLimit, func(header *tar.Header, r io.Reader) error {
		if header.Name != "manifest.json" {
			return nil
		}
		if sources != nil || header.Typeflag == tar.TypeDir || header.Size > 2<<20 {
			return errors.New("Invalid logs manifest")
		}
		var manifest struct {
			Sources []exportSource `json:"sources"`
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if decodeJSON(raw, &manifest) != nil || manifest.Sources == nil {
			return errors.New("Invalid logs manifest")
		}
		for _, source := range manifest.Sources {
			if len(source.Name) > 200 || source.Bytes != nil && *source.Bytes < 0 {
				return errors.New("Invalid logs source")
			}
			switch source.Status {
			case "complete", "truncated", "offline", "timeout", "unsupported", "failed", "capacity", "too_large":
			default:
				return errors.New("Invalid logs source status")
			}
		}
		sources = manifest.Sources
		return nil
	})
	if err == nil && sources == nil {
		err = errors.New("The export did not contain manifest.json")
	}
	return sources, err
}

type logRecord struct {
	stamp, source string
	data          []byte
}

func logLess(a, b logRecord) bool {
	if a.stamp != b.stamp {
		return a.stamp < b.stamp
	}
	return a.source < b.source
}

func logsTimeline(bundle, out, level, requestID string) (entries, omitted int, retErr error) {
	input, err := os.Open(bundle)
	if err != nil {
		return 0, 0, err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() > logArchiveLimit {
		return 0, 0, errors.New("Diagnostics archive exceeds 512 MiB")
	}
	dir, err := os.MkdirTemp(filepath.Dir(out), ".logs-timeline-")
	if err != nil {
		return 0, 0, err
	}
	defer os.RemoveAll(dir)
	var rows []logRecord
	var chunks []string
	size := 0
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if len(chunks) >= 256 {
			return errors.New("Too many timeline chunks")
		}
		sort.SliceStable(rows, func(i, j int) bool { return logLess(rows[i], rows[j]) })
		f, err := os.CreateTemp(dir, "chunk-")
		if err != nil {
			return err
		}
		w := bufio.NewWriter(f)
		for _, r := range rows {
			if _, err = w.Write(r.data); err != nil {
				break
			}
			if err = w.WriteByte('\n'); err != nil {
				break
			}
		}
		err = errors.Join(err, w.Flush(), f.Close())
		if err == nil {
			chunks = append(chunks, f.Name())
			clear(rows)
			rows = rows[:0]
			size = 0
		}
		return err
	}
	err = readLocalArchive(input, logArchiveLimit, func(header *tar.Header, r io.Reader) error {
		name := filepath.Base(header.Name)
		suffix := filepath.Ext(name)
		if len(header.Name) > 240 {
			return errors.New("Unsafe diagnostics archive entry")
		}
		if header.Typeflag == tar.TypeDir || name == "events.jsonl" || (suffix != ".log" && suffix != ".jsonl" && suffix != ".stderr") {
			return nil
		}
		source := sanitizeText(header.Name, 0)
		reader := bufio.NewReaderSize(r, 64<<10)
		for {
			line, readErr := reader.ReadSlice('\n')
			if errors.Is(readErr, bufio.ErrBufferFull) {
				omitted++
				for errors.Is(readErr, bufio.ErrBufferFull) {
					_, readErr = reader.ReadSlice('\n')
				}
				if readErr == nil {
					continue
				}
				if errors.Is(readErr, io.EOF) {
					break
				}
				return readErr
			}
			if len(line) > 0 {
				row, valid, selected := makeLogRecord(line, source, level, requestID)
				if !valid {
					omitted++
				}
				if selected {
					size += len(row.data) + 1
					rows = append(rows, row)
					if size >= 4<<20 {
						if err := flush(); err != nil {
							return err
						}
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return readErr
			}
		}
		return nil
	})
	if err != nil {
		return 0, omitted, err
	}
	if err = flush(); err != nil {
		return 0, omitted, err
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, omitted, err
	}
	defer func() {
		if err := f.Close(); retErr == nil {
			retErr = err
		}
		if retErr != nil {
			os.Remove(out)
		}
	}()
	entries, err = mergeLogs(f, chunks)
	return entries, omitted, err
}

func makeLogRecord(line []byte, source, level, id string) (logRecord, bool, bool) {
	var value map[string]any
	if decodeJSON(line, &value) != nil {
		return logRecord{}, false, false
	}
	var stamp time.Time
	switch raw := value["time"].(type) {
	case string:
		various := []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02"}
		for _, layout := range various {
			if parsed, err := time.Parse(layout, raw); err == nil {
				stamp = parsed
				break
			}
		}
	case json.Number:
		n, err := raw.Float64()
		if err == nil && n >= -8640000000000000 && n <= 8640000000000000 {
			stamp = time.UnixMilli(int64(n))
		}
	}
	if stamp.IsZero() {
		return logRecord{}, false, false
	}
	severity := float64(logLevels[textOf(value["level"])])
	if raw, ok := value["level"].(json.Number); ok {
		severity, _ = raw.Float64()
	}
	if severity < float64(logLevels[level]) && level != "" || id != "" && textOf(value["requestId"]) != id {
		return logRecord{}, true, false
	}
	value = sanitizeLog(value, 0).(map[string]any)
	date := stamp.UTC().Format(isoMillis)
	value["time"], value["source"] = date, source
	raw, _ := json.Marshal(value)
	return logRecord{date, source, raw}, true, true
}

type logChunk struct {
	logRecord
	index int
	scan  *bufio.Scanner
}
type logHeap []*logChunk

func (h logHeap) Len() int { return len(h) }
func (h logHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	if a.stamp == b.stamp && a.source == b.source {
		return a.index < b.index
	}
	return logLess(a.logRecord, b.logRecord)
}
func (h logHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *logHeap) Push(v any)   { *h = append(*h, v.(*logChunk)) }
func (h *logHeap) Pop() any {
	values := *h
	item := values[len(values)-1]
	values[len(values)-1] = nil
	*h = values[:len(values)-1]
	return item
}
func (chunk *logChunk) next() bool {
	if !chunk.scan.Scan() {
		return false
	}
	var fields struct{ Time, Source string }
	data := chunk.scan.Bytes()
	_ = json.Unmarshal(data, &fields)
	chunk.logRecord = logRecord{fields.Time, fields.Source, data}
	return true
}
func mergeLogs(out io.Writer, files []string) (int, error) {
	var heads logHeap
	for i, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		scan := bufio.NewScanner(f)
		scan.Buffer(make([]byte, 4096), 512<<10)
		chunk := &logChunk{index: i, scan: scan}
		if chunk.next() {
			heap.Push(&heads, chunk)
		} else if scan.Err() != nil {
			return 0, scan.Err()
		}
	}
	count, written := 0, 0
	w := bufio.NewWriter(out)
	for heads.Len() > 0 {
		chunk := heap.Pop(&heads).(*logChunk)
		written += len(chunk.data) + 1
		if written > logArchiveLimit {
			return count, errors.New("Timeline output exceeds 512 MiB")
		}
		if _, err := w.Write(chunk.data); err != nil {
			return count, err
		}
		if err := w.WriteByte('\n'); err != nil {
			return count, err
		}
		count++
		if chunk.next() {
			heap.Push(&heads, chunk)
		} else if chunk.scan.Err() != nil {
			return count, chunk.scan.Err()
		}
	}
	return count, w.Flush()
}

var secretField = regexp.MustCompile(`(?i)password|secret|authorization|cookie|credentials|api.?key|access.?key|private.?key`)
var tokenField = regexp.MustCompile(`(?i)token(?:[^a-z]|$)`)
var logField = regexp.MustCompile(`[\w.-]+(?:\\?["'])?[\t ]*[:=][\t ]*`)
var logPrefix = regexp.MustCompile(`(?i)\b(?:bearer|basic)[\t ]+[^\s"'\\,;]+`)
var logURL = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]{0,31}://)[^\s/:@]+:[^\s/@]+@`)
var logPEM = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?(?:-----END [^-]*PRIVATE KEY-----|$)`)
var logTokens = regexp.MustCompile(`\b(?:sk-|gh[pousr]_|github_pat_|glpat-|xox[baprs]-|npm_|fg(?:[kro]|reg|dl)_)[a-zA-Z0-9_-]+`)

func isSecretField(s string) bool { return secretField.MatchString(s) || tokenField.MatchString(s) }
func sanitizeText(s string, depth int) string {
	if len(s) > 32<<10 {
		s = s[:32<<10]
	}
	trim := strings.TrimSpace(s)
	if (strings.HasPrefix(trim, "[") || strings.HasPrefix(trim, "{")) && depth < 8 {
		var parsed any
		if decodeJSON([]byte(trim), &parsed) == nil {
			raw, _ := json.Marshal(sanitizeLog(parsed, depth+1))
			return string(raw)
		}
	}
	matches := logField.FindAllStringIndex(s, -1)
	var result strings.Builder
	prev := 0
	for i, match := range matches {
		start, end := match[0], match[1]
		if start < prev || !isSecretField(s[start:end]) {
			continue
		}
		limit := len(s)
		if i+1 < len(matches) {
			limit = matches[i+1][0]
		}
		if end < len(s) && (s[end] == '"' || s[end] == '\'') {
			quote := s[end]
			limit = len(s)
			for at := end + 1; at < len(s); at++ {
				if s[at] == '\\' {
					at++
					continue
				}
				if s[at] == quote {
					limit = at + 1
					break
				}
			}
		} else if stop := strings.IndexAny(s[end:limit], "\r\n,;&}"); stop >= 0 {
			limit = end + stop
		}
		if end == limit {
			continue
		}
		result.WriteString(s[prev:end])
		result.WriteString("[REDACTED]")
		if i+1 < len(matches) && limit == matches[i+1][0] && s[limit-1] == ' ' {
			result.WriteByte(' ')
		}
		prev = limit
	}
	result.WriteString(s[prev:])
	s = logPEM.ReplaceAllString(result.String(), "[REDACTED]")
	s = logPrefix.ReplaceAllStringFunc(s, func(value string) string { return value[:strings.IndexAny(value, " \t")] + " [REDACTED]" })
	s = logURL.ReplaceAllString(s, "${1}[REDACTED]@")
	return logTokens.ReplaceAllString(s, "[REDACTED]")
}
func sanitizeLog(value any, depth int) any {
	if depth > 8 {
		return "[TRUNCATED]"
	}
	switch v := value.(type) {
	case string:
		return sanitizeText(v, depth)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i >= 100 {
				delete(v, k)
			} else if isSecretField(k) {
				v[k] = "[REDACTED]"
			} else {
				v[k] = sanitizeLog(v[k], depth+1)
			}
		}
		return v
	case []any:
		v = v[:min(len(v), 100)]
		for i, x := range v {
			v[i] = sanitizeLog(x, depth+1)
		}
		return v
	default:
		return value
	}
}
