package logging

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
)

var requestHeaders = []string{
	"x-role", "x-hostname", "x-timezone", "x-locale", "x-authenticator", "x-data-source",
	"x-request-source", "referer", "user-agent",
}

type RequestOptions struct {
	App string
	// RoutePattern returns the matched router template, for example the pattern from ServeMux.Handler.
	RoutePattern func(*http.Request) string
	// Skip adds exceptions to the default API-only scope. Health checks are always skipped.
	Skip           func(*http.Request) bool
	RequestHeaders []string
}

type requestLoggerKey struct{}

type requestLogContext struct {
	id     string
	logger *slog.Logger
}

// FromContext returns the request-scoped logger when middleware attached one.
func FromContext(ctx context.Context) *slog.Logger {
	if request, ok := ctx.Value(requestLoggerKey{}).(requestLogContext); ok {
		return request.logger
	}
	return silentLogger
}

// Middleware logs app-relative API requests. Install it inside apierror.Middleware so the public
// response and the request-scoped logger use the same request ID.
func (p *Provider) Middleware(next http.Handler, options RequestOptions) http.Handler {
	if p == nil {
		return next
	}
	logger := p.Logger("request")
	headers := slices.Clone(options.RequestHeaders)
	if headers == nil {
		headers = requestHeaders
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if (path != "/api" && !strings.HasPrefix(path, "/api/")) || path == "/api/healthz" || (options.Skip != nil && options.Skip(r)) {
			next.ServeHTTP(w, r)
			return
		}
		route := r.Pattern
		if options.RoutePattern != nil {
			route = options.RoutePattern(r)
		}
		path = templatePath(route)
		id := apierror.RequestID(r)
		requestLogger := logger.With("requestId", id)
		ctx := context.WithValue(r.Context(), requestLoggerKey{}, requestLogContext{id: id, logger: requestLogger})
		r = r.WithContext(ctx)
		started := time.Now()
		method := r.Method
		prefix := method + " " + path
		var base []slog.Attr
		if options.App != "" {
			base = append(base, slog.String("app", options.App))
		}
		if requestLogger.Enabled(ctx, slog.LevelDebug) {
			start := map[string]any{"method": method, "path": path, "query": safeParameters(r.URL.Query(), false), "caller": requestCaller(r.Header), "headers": safeHeaders(r, headers)}
			requestLogger.LogAttrs(ctx, slog.LevelDebug, prefix+" started", append(base, slog.Any("req", start))...)
		}
		capture, wrapped := captureResponse(w)
		defer func() {
			failure := recover()
			code := capture.status
			if failure != nil {
				if failure != http.ErrAbortHandler {
					code = http.StatusInternalServerError
					if status, ok := failure.(interface{ HTTPStatus() int }); ok && status.HTTPStatus() >= 400 && status.HTTPStatus() <= 599 {
						code = status.HTTPStatus()
					}
					logCompletion(ctx, requestLogger, r, path, headers, base, prefix, code, capture, started, failure)
				}
				panic(failure)
			}
			if code == 0 {
				code = http.StatusOK
				capture.commit(code)
			}
			logCompletion(ctx, requestLogger, r, path, headers, base, prefix, code, capture, started, nil)
		}()
		next.ServeHTTP(wrapped, r)
	})
}

func logCompletion(ctx context.Context, logger *slog.Logger, r *http.Request, path string, headers []string, base []slog.Attr, prefix string, code int, capture *responseCapture, started time.Time, failure any) {
	level := slog.LevelInfo
	message := prefix + " " + strconv.Itoa(code) + " completed"
	if failure != nil {
		level = slog.LevelError
		message = prefix + " failed"
	} else if code >= 500 {
		level = slog.LevelError
		message = prefix + " " + strconv.Itoa(code) + " failed"
	} else if code >= 400 {
		level = slog.LevelWarn
	}
	if !logger.Enabled(ctx, level) {
		return
	}
	fields := requestFields(r, path)
	if code >= 400 {
		fields["headers"] = safeHeaders(r, headers)
	}
	response := map[string]any{"status": code}
	if capture.hasLength {
		response["contentLength"] = capture.length
	}
	attrs := append(base, slog.Any("req", fields), slog.Any("res", response), slog.Int64("durationMs", time.Since(started).Milliseconds()))
	if failure != nil {
		if _, ok := failure.(error); !ok {
			failure = fmt.Errorf("%v", failure)
		}
		attrs = append(attrs, slog.Any("err", failure))
	}
	logger.LogAttrs(ctx, level, message, attrs...)
}

func templatePath(pattern string) string {
	if _, path, ok := strings.Cut(pattern, " "); ok {
		pattern = path
	}
	if slash := strings.IndexByte(pattern, '/'); slash >= 0 {
		return strings.TrimSuffix(pattern[slash:], "{$}")
	}
	return "*"
}

func requestFields(r *http.Request, path string) map[string]any {
	return map[string]any{
		"method": r.Method,
		"path":   path,
		"params": safeParameters(routeParameters(r, path), true),
		"query":  safeParameters(r.URL.Query(), false),
		"caller": requestCaller(r.Header),
	}
}

func routeParameters(r *http.Request, template string) url.Values {
	values := make(url.Values)
	if !strings.Contains(template, "{") {
		return values
	}
	path := r.URL.EscapedPath()
	for segment := range strings.SplitSeq(template, "/") {
		value, remaining, _ := strings.Cut(path, "/")
		path = remaining
		if !strings.HasPrefix(segment, "{") || !strings.HasSuffix(segment, "}") {
			continue
		}
		name := segment[1 : len(segment)-1]
		if name, wildcard := strings.CutSuffix(name, "..."); wildcard {
			if value != "" || remaining != "" {
				values.Set(name, redacted)
			}
			break
		}
		if matched := r.PathValue(name); matched != "" {
			values.Set(name, matched)
		} else if decoded, err := url.PathUnescape(value); err == nil {
			values.Set(name, decoded)
		}
	}
	return values
}

var (
	shortParameter  = regexp.MustCompile(`^(?:-?(?:0|[1-9][0-9]{0,2})|[a-z][a-zA-Z_-]{0,15})$`)
	identifier      = regexp.MustCompile(`(?i)^(?:0|[1-9][0-9]{0,19}|[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})$`)
	unsignedDecimal = regexp.MustCompile(`^(?:0|[1-9][0-9]*)$`)
)

func allowedParameter(key, value string) bool {
	if len(value) > 100 || sensitiveParameter.MatchString(key) {
		return false
	}
	var min, max int
	switch key {
	case "limit", "pageSize":
		min, max = 1, 1_000
	case "page":
		min, max = 1, 1_000_000_000
	case "offset":
		min, max = 0, 1_000_000_000
	}
	if max != 0 {
		number, err := strconv.Atoi(value)
		return err == nil && number >= min && number <= max && unsignedDecimal.MatchString(value)
	}
	return shortParameter.MatchString(value) || ((key == "id" || strings.HasSuffix(key, "Id")) && identifier.MatchString(value))
}

func safeParameters(values url.Values, mask bool) map[string]string {
	result := make(map[string]string, min(len(values), 20))
	for key, list := range values {
		if len(result) >= 20 {
			break
		}
		if len(key) > 64 || len(list) == 0 {
			continue
		}
		if allowedParameter(key, list[0]) {
			result[key] = list[0]
		} else if mask {
			result[key] = redacted
		}
	}
	return result
}

func requestCaller(h http.Header) string {
	switch {
	case h.Get("X-Nocobase-Runner-Key") != "":
		return "runner"
	case h.Get("X-Nocobase-Run-Token") != "":
		return "agentRun"
	case h.Get("X-Nocobase-Client") == "cli":
		return "cli"
	case h.Get("X-Nocobase-Client") == "mcp":
		return "mcp"
	case h.Get("X-API-Key") != "":
		return "apiKey"
	case h.Get("Cookie") != "":
		return "browser"
	default:
		return "anonymous"
	}
}

func safeHeaders(r *http.Request, names []string) map[string]string {
	headers := make(map[string]string, len(names))
	for _, name := range names {
		key := strings.ToLower(name)
		if sensitiveParameter.MatchString(key) {
			continue
		}
		value := r.Header.Get(name)
		if value == "" {
			continue
		}
		if key == "referer" {
			parsed, err := url.Parse(value)
			if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
				continue
			}
			value = parsed.Scheme + "://" + parsed.Host
		}
		headers[key] = boundText(value, 1024)
	}
	return headers
}

type responseCapture struct {
	http.ResponseWriter
	status    int
	length    int64
	hasLength bool
}

func (w *responseCapture) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseCapture) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	if w.status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.commit(code)
	}
}

func (w *responseCapture) Write(data []byte) (int, error) {
	// Keep the original writer's implicit header generation, including Content-Type sniffing.
	n, err := w.ResponseWriter.Write(data)
	if w.status == 0 && err == nil {
		w.commit(http.StatusOK)
	}
	return n, err
}

func (w *responseCapture) commit(code int) {
	w.status = code
	if size, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil && size >= 0 {
		w.length, w.hasLength = size, true
	}
}

func (w *responseCapture) Push(target string, options *http.PushOptions) error {
	for inner := w.ResponseWriter; inner != nil; inner = unwrapWriter(inner) {
		if pusher, ok := inner.(http.Pusher); ok {
			return pusher.Push(target, options)
		}
	}
	return http.ErrNotSupported
}

type flushCapability struct{ capture *responseCapture }

func (w flushCapability) FlushError() error {
	err := http.NewResponseController(w.capture.ResponseWriter).Flush()
	if err == nil && w.capture.status == 0 {
		w.capture.commit(http.StatusOK)
	}
	return err
}

func (w flushCapability) Flush() { _ = w.FlushError() }

type hijackCapability struct{ capture *responseCapture }

func (w hijackCapability) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(w.capture.ResponseWriter).Hijack()
	if err == nil && w.capture.status == 0 {
		w.capture.status = http.StatusSwitchingProtocols
	}
	return conn, buffer, err
}

func unwrapWriter(w http.ResponseWriter) http.ResponseWriter {
	if wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
		return wrapper.Unwrap()
	}
	return nil
}

func captureResponse(w http.ResponseWriter) (*responseCapture, http.ResponseWriter) {
	capture := &responseCapture{ResponseWriter: w}
	var flush, hijack bool
	for inner := w; inner != nil && !(flush && hijack); inner = unwrapWriter(inner) {
		_, flusher := inner.(http.Flusher)
		_, flushError := inner.(interface{ FlushError() error })
		_, hijacker := inner.(http.Hijacker)
		flush, hijack = flush || flusher || flushError, hijack || hijacker
	}
	switch {
	case flush && hijack:
		return capture, struct {
			*responseCapture
			flushCapability
			hijackCapability
		}{capture, flushCapability{capture}, hijackCapability{capture}}
	case flush:
		return capture, struct {
			*responseCapture
			flushCapability
		}{capture, flushCapability{capture}}
	case hijack:
		return capture, struct {
			*responseCapture
			hijackCapability
		}{capture, hijackCapability{capture}}
	default:
		return capture, capture
	}
}
