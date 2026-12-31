package runners

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

const diagnosticsLimit = 20 << 20

type DiagnosticsWindow struct {
	Since  time.Time `json:"since"`
	Until  time.Time `json:"until"`
	RunIDs *[]string `json:"runIds,omitempty"`
	Level  string    `json:"level,omitempty"`
}

type diagnosticRequest struct {
	id              string
	expires         time.Time
	window          DiagnosticsWindow
	maxBytes        int64
	sent, uploading bool
	done            chan error
	ctx             context.Context
	sink            func(context.Context, string, []byte) error
}

type diagnosticKey struct {
	host   *host.Host
	runner string
}

type diagnosticQueue struct {
	mu      sync.Mutex
	pending map[diagnosticKey]*diagnosticRequest
}

var diagnostics diagnosticQueue
var toolDetections sync.Map

func (s *service) takeDetection(runnerID string) bool {
	_, ok := toolDetections.LoadAndDelete(runnerID)
	return ok
}

// CollectDiagnostics queues one authorized collection for the next heartbeat and
// passes sanitized records to the caller without storing runner files on disk.
func CollectDiagnostics(ctx context.Context, h *host.Host, runnerID string, window DiagnosticsWindow, maxBytes int64, sink func(context.Context, string, []byte) error) error {
	if window.Until.Sub(window.Since) <= 0 || window.Until.Sub(window.Since) > 171*time.Hour || maxBytes < 128<<10 || maxBytes > diagnosticsLimit || sink == nil {
		return invalid("Invalid diagnostics collection window or budget.")
	}
	if window.Level != "" && !slices.Contains([]string{"trace", "debug", "info", "warn", "error", "fatal"}, window.Level) {
		return invalid("Invalid diagnostics log level.")
	}
	if window.RunIDs != nil {
		if len(*window.RunIDs) > 500 {
			return invalid("Too many diagnostic run IDs.")
		}
		for _, id := range *window.RunIDs {
			if !diagnosticRunID.MatchString(id) {
				return invalid("Invalid diagnostic run ID.")
			}
		}
	}
	runner, err := getRunner(ctx, h.DB, runnerID)
	if err != nil {
		return err
	}
	if runner.public["status"] != "online" || !slices.Contains(array(runner.public["features"]), any("diagnostics")) {
		return fail(apierror.FailedPrecondition, "FAILED_PRECONDITION", "The runner is offline or does not support diagnostics.")
	}
	var bytes [16]byte
	fillRandom(bytes[:])
	bytes[6] = bytes[6]&15 | 64
	bytes[8] = bytes[8]&63 | 128
	requestID := fmt.Sprintf("%x-%x-%x-%x-%x", bytes[:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:])
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	item := &diagnosticRequest{id: requestID, expires: deadline, window: window, maxBytes: maxBytes, done: make(chan error, 1), ctx: ctx, sink: sink}
	key := diagnosticKey{h, runnerID}
	diagnostics.mu.Lock()
	if diagnostics.pending == nil {
		diagnostics.pending = map[diagnosticKey]*diagnosticRequest{}
	}
	if diagnostics.pending[key] != nil {
		diagnostics.mu.Unlock()
		return fail(apierror.ResourceExhausted, "RESOURCE_EXHAUSTED", "A diagnostics collection is already pending for this runner.")
	}
	diagnostics.pending[key] = item
	diagnostics.mu.Unlock()
	defer func() { diagnostics.mu.Lock(); delete(diagnostics.pending, key); diagnostics.mu.Unlock() }()
	select {
	case err := <-item.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q *diagnosticQueue) take(h *host.Host, runnerID string) object {
	q.mu.Lock()
	defer q.mu.Unlock()
	item := q.pending[diagnosticKey{h, runnerID}]
	if item == nil || item.sent || time.Now().After(item.expires) {
		return nil
	}
	item.sent = true
	return object{"requestId": item.id, "window": item.window, "maxBytes": item.maxBytes, "expiresAt": timestamp(item.expires)}
}

func (s *service) diagnosticsUpload(w http.ResponseWriter, r *http.Request) error {
	runnerID, err := Authenticate(r.Context(), s.h, r, "")
	if err != nil {
		return err
	}
	if r.Header.Get("Content-Type") != "application/gzip" || r.Body == http.NoBody {
		return invalid("Expected gzip diagnostics records")
	}
	diagnostics.mu.Lock()
	item := diagnostics.pending[diagnosticKey{s.h, runnerID}]
	if item == nil || !item.sent || item.uploading || item.id != r.PathValue("requestId") || time.Now().After(item.expires) {
		diagnostics.mu.Unlock()
		return forbidden("No unconsumed diagnostics request belongs to this runner")
	}
	item.uploading = true
	diagnostics.mu.Unlock()
	ctx, cancel := context.WithDeadline(r.Context(), item.expires)
	defer cancel()
	stopCollection := context.AfterFunc(item.ctx, cancel)
	defer stopCollection()
	stop := context.AfterFunc(ctx, func() { _ = r.Body.Close() })
	defer stop()
	err = item.consume(ctx, http.MaxBytesReader(w, r.Body, item.maxBytes))
	item.done <- err
	if err != nil {
		return err
	}
	return data(w, object{"ok": true})
}

var diagnosticFilename = regexp.MustCompile(`^(?:runner\.\d{4}-\d{2}-\d{2}\.\d+\.log|runs/\d{4}-\d{2}-\d{2}/[A-Za-z0-9_-]+\.(?:log|stderr))$`)
var diagnosticRunID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,120}$`)
var diagnosticDate = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
var diagnosticSecret = regexp.MustCompile(`(?i)(?:fg(?:reg|dl|k|r|o)_[A-Za-z0-9_-]+|\b(?:Bearer|Basic)\s+[A-Za-z0-9+/=_\-.]+|\b(?:[A-Za-z0-9_]*token|[A-Za-z0-9_]*secret|password|api[_-]?key|authorization)["']?\s*[:=]\s*["']?[^\s"',;]+|[a-z][a-z0-9+.-]*://[^/@\s]+:[^/@\s]+@)`)

func (d *diagnosticRequest) allows(file string) bool {
	if !diagnosticFilename.MatchString(file) {
		return false
	}
	day, err := time.Parse("2006-01-02", diagnosticDate.FindString(file))
	if err != nil || !day.Before(d.window.Until) || !day.Add(24*time.Hour).After(d.window.Since) {
		return false
	}
	if d.window.RunIDs != nil && strings.HasPrefix(file, "runs/") {
		base := path.Base(file)
		return slices.Contains(*d.window.RunIDs, strings.TrimSuffix(base, path.Ext(base)))
	}
	return true
}

func (d *diagnosticRequest) consume(ctx context.Context, body io.Reader) error {
	gzipBody, err := gzip.NewReader(body)
	if err != nil {
		return invalid("Invalid gzip diagnostics upload.")
	}
	defer gzipBody.Close()
	limited := &io.LimitedReader{R: gzipBody, N: d.maxBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	environment, manifest := false, false
	seen := map[string]int{}
	current := ""
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if manifest {
			return invalid("Diagnostics manifest must be the final record.")
		}
		var record object
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			return invalid("Invalid diagnostics record.")
		}
		switch record["type"] {
		case "environment":
			if environment {
				return invalid("Diagnostics upload contains duplicate environment records.")
			}
			environment = true
			safe := object{}
			for _, key := range []string{"version", "os", "release", "arch", "node"} {
				v, ok := record[key].(string)
				if !ok || len(v) > 100 {
					return invalid("Invalid diagnostics environment.")
				}
				safe[key] = diagnosticSecret.ReplaceAllString(v, "[redacted]")
			}
			raw, ok := record["tools"].([]any)
			if !ok || len(raw) > 30 {
				return invalid("Invalid diagnostics tools.")
			}
			tools := []object{}
			for _, entry := range raw {
				t := mapping(entry)
				name, ok := t["tool"].(string)
				if !ok || len(name) > 50 {
					return invalid("Invalid diagnostics tool.")
				}
				version := t["version"]
				if version != nil {
					v, ok := version.(string)
					if !ok || len(v) > 100 {
						return invalid("Invalid diagnostics tool version.")
					}
					version = diagnosticSecret.ReplaceAllString(v, "[redacted]")
				}
				tools = append(tools, object{"tool": diagnosticSecret.ReplaceAllString(name, "[redacted]"), "version": version})
			}
			safe["tools"] = tools
			b, _ := json.Marshal(safe)
			if err = d.sink(ctx, "environment.json", append(b, '\n')); err != nil {
				return err
			}
		case "log":
			if !environment {
				return invalid("Diagnostics logs must follow the environment record.")
			}
			file := text(record["file"])
			if !d.allows(file) {
				return invalid("Diagnostics file is outside the requested scope.")
			}
			if _, ok := seen[file]; ok && file != current {
				return invalid("Diagnostics files must not be interleaved.")
			}
			current = file
			entry := mapping(record["entry"])
			msg, ok := entry["msg"].(string)
			if !ok || len(msg) > 32768 {
				return invalid("Invalid diagnostics log entry.")
			}
			safe := object{"msg": diagnosticSecret.ReplaceAllString(msg, "[redacted]")}
			for _, key := range []string{"time", "level"} {
				switch v := entry[key].(type) {
				case string:
					if len(v) > 100 {
						return invalid("Invalid diagnostics log entry.")
					}
					safe[key] = diagnosticSecret.ReplaceAllString(v, "[redacted]")
				case float64:
					safe[key] = v
				default:
					return invalid("Invalid diagnostics log entry.")
				}
			}
			seen[file]++
			b, _ := json.Marshal(safe)
			if err = d.sink(ctx, file, append(b, '\n')); err != nil {
				return err
			}
		case "manifest":
			if !environment {
				return invalid("Diagnostics upload has no environment record.")
			}
			files, ok := record["files"].([]any)
			if !ok || len(files) > 512 {
				return invalid("Invalid diagnostics manifest.")
			}
			if _, ok = record["truncated"].(bool); !ok {
				return invalid("Invalid diagnostics manifest.")
			}
			listed := map[string]bool{}
			for _, entry := range files {
				file := text(mapping(entry)["file"])
				if !d.allows(file) || listed[file] {
					return invalid("Invalid diagnostics manifest file.")
				}
				listed[file] = true
			}
			for file := range seen {
				if !listed[file] {
					return invalid("Diagnostics manifest does not describe the uploaded files.")
				}
			}
			manifest = true
		default:
			return invalid("Invalid diagnostics record type.")
		}
	}
	var tooLarge *http.MaxBytesError
	if limited.N == 0 || errors.As(scanner.Err(), &tooLarge) {
		return apierror.New(apierror.Options{Status: apierror.ResourceExhausted, HTTPStatus: http.StatusRequestEntityTooLarge, Reason: "RESOURCE_EXHAUSTED", Domain: "agents", Message: "Diagnostics upload exceeds its byte budget"})
	}
	if scanner.Err() != nil || !manifest {
		return invalid("Invalid or incomplete diagnostics upload.")
	}
	return nil
}
