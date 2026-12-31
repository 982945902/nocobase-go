package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"nocobase.local/server/internal/apikeys"
)

const maxResponseChars = 64 * 1024

var pathParam = regexp.MustCompile(`^\{[^{}./]+\}$`)

func (s server) invoke(parent *http.Request, a action, input object) toolResult {
	cmd := a.command
	query := make(url.Values)
	spread := object{}
	var body any
	if a.input.wholeBody {
		body = input["body"]
	}
	for name, value := range input {
		switch a.input.fields[name] {
		case "path":
		case "query":
			items, array := value.([]any)
			if !array {
				items = []any{value}
			}
			for _, item := range items {
				query.Add(name, scalar(capPage(name, item)))
			}
		case "body":
			spread[name] = capPage(name, value)
		default:
			if !a.input.wholeBody || name != "body" {
				return failure("INVALID_ARGUMENT", "Unknown input "+quoted(name)+"; see the action's inputSchema.", 0)
			}
		}
	}
	for _, name := range a.input.pageSizes {
		if _, present := input[name]; present {
			continue
		}
		if a.input.fields[name] == "query" {
			query.Set(name, strconv.Itoa(maxPageSize))
		} else if a.input.fields[name] == "body" {
			spread[name] = maxPageSize
		}
	}
	if !a.input.wholeBody && (len(spread) != 0 || cmd.Body != nil) {
		body = spread
	}
	bindingBody, _ := body.(object)
	for name, value := range bindingBody {
		if pageField(name) {
			bindingBody[name] = capPage(name, value)
		}
	}
	path, invalid := fillPath(cmd.Path, func(name string) (any, bool) {
		value, present := input[name]
		return value, present && a.input.fields[name] == "path"
	})
	if invalid != "" {
		return failure("INVALID_ARGUMENT", invalid, 0)
	}
	// Validate the final target before performing even the command's optional read.
	req := localRequest(parent, cmd.Method, path, query)
	if !matchesRoute(s.routePattern(req), cmd.Method, cmd.Path) {
		return failure("INVALID_ARGUMENT", "The action path does not match its API route.", 0)
	}
	if binding := cmd.ReadBinding; binding != nil && bindingBody != nil {
		if _, set := bindingBody[binding.BodyField]; !set {
			readPath, invalid := fillPath(binding.Path, func(parameter string) (any, bool) {
				name, mapped := binding.Params[parameter]
				value, present := input[name]
				return value, mapped && present
			})
			if invalid != "" {
				return failure("INVALID_ARGUMENT", invalid, 0)
			}
			read := localRequest(parent, http.MethodGet, readPath, nil)
			if !matchesRoute(s.routePattern(read), http.MethodGet, binding.Path) {
				return failure("INVALID_ARGUMENT", "The action's read binding does not match its API route.", 0)
			}
			response := s.send(read)
			if response.status >= 200 && response.status < 300 && !response.truncated {
				var envelope object
				if json.Unmarshal(response.body.Bytes(), &envelope) == nil {
					data, ok := envelope["data"].(object)
					if !ok {
						data = envelope
					}
					if value, present := data[binding.ResponseField]; present {
						bindingBody[binding.BodyField] = value
					}
				}
			}
		}
	}
	_, suppliedWhole := input["body"]
	if cmd.Method != http.MethodGet && (body != nil || a.input.wholeBody && suppliedWhole) {
		payload, err := json.Marshal(body)
		if err != nil {
			return failure("INVALID_ARGUMENT", "The action body must be JSON.", 0)
		}
		req.Body = io.NopCloser(bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/json")
	}
	if a.input.operationKey || cmd.Idempotency != nil && strings.EqualFold(cmd.Idempotency.Header, "Idempotency-Key") {
		req.Header.Set("Idempotency-Key", fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()))
	}
	response := s.send(req)
	bodyText := redact(strings.ToValidUTF8(response.body.String(), "\uFFFD"), req.Header.Get(apikeys.Header), response.truncated)
	if response.truncated {
		bodyText += "\n\n[Truncated: the response is longer than 65536 characters and only the first 65536 are shown. Ask for less, such as a smaller page or fewer fields.]"
	}
	if bodyText == "" {
		bodyText = strings.TrimSpace(fmt.Sprintf("%d %s", response.status, http.StatusText(response.status)))
	}
	result := textResult(bodyText)
	result.IsError = response.status >= 400
	return result
}

func fillPath(template string, field func(string) (any, bool)) (string, string) {
	parts := strings.Split(template, "/")
	for i, part := range parts {
		if !strings.ContainsAny(part, "{}") {
			continue
		}
		if !pathParam.MatchString(part) {
			return "", "The action has an unsupported path template."
		}
		name := part[1 : len(part)-1]
		value, present := field(name)
		if !present {
			return "", "Missing input " + quoted(name) + "."
		}
		var segment string
		switch value.(type) {
		case string, float64, json.Number, bool:
			segment = scalar(value)
		}
		if segment == "" || segment == "." || segment == ".." {
			return "", `A path input cannot be empty, "." or "..".`
		}
		if strings.ContainsAny(segment, "/\\") || strings.ContainsFunc(segment, unicode.IsControl) {
			return "", "A path input must stay within one nonempty path segment."
		}
		parts[i] = url.PathEscape(segment)
	}
	return strings.Join(parts, "/"), ""
}

func matchesRoute(pattern, method, template string) bool {
	nativeMethod, native, ok := strings.Cut(pattern, " ")
	if !ok || nativeMethod != method {
		return false
	}
	actual, expected := strings.Split(native, "/"), strings.Split(template, "/")
	if len(actual) != len(expected) {
		return false
	}
	for i, part := range expected {
		if pathParam.MatchString(part) {
			if !pathParam.MatchString(actual[i]) || actual[i] == "{$}" {
				return false
			}
		} else if actual[i] != part {
			return false
		}
	}
	return true
}

func scalar(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	raw, _ := json.Marshal(value)
	return string(raw)
}

func capPage(name string, value any) any {
	if !pageField(name) {
		return value
	}
	switch size := value.(type) {
	case float64:
		return min(size, maxPageSize)
	case string:
		numeric := strings.TrimSpace(size)
		parsed, _ := strconv.ParseFloat(numeric, 64)
		if parsed > maxPageSize || math.IsInf(parsed, 0) {
			return strconv.Itoa(maxPageSize)
		}
		if len(numeric) > 2 && numeric[0] == '0' && strings.ContainsRune("xXoObB", rune(numeric[1])) && !strings.Contains(numeric, "_") {
			integer, err := strconv.ParseUint(numeric, 0, 64)
			if err == nil && integer > maxPageSize || errors.Is(err, strconv.ErrRange) {
				return strconv.Itoa(maxPageSize)
			}
		}
	}
	return value
}

func localRequest(parent *http.Request, method, path string, query url.Values) *http.Request {
	// The path is assembled from the stock catalog and encoded path segments only.
	req, _ := http.NewRequestWithContext(parent.Context(), method, path, nil)
	req.URL.RawQuery = query.Encode()
	req.RequestURI = req.URL.RequestURI()
	req.Host, req.RemoteAddr, req.TLS = parent.Host, parent.RemoteAddr, parent.TLS
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Nocobase-Client", "mcp")
	for _, name := range []string{apikeys.Header, "Origin", "Referer", "Sec-Fetch-Site", "Accept-Language", "User-Agent", "X-Forwarded-For", "X-Real-Ip"} {
		if value := parent.Header.Get(name); value != "" {
			req.Header.Set(name, value)
		}
	}
	return req
}

type captured struct {
	header         http.Header
	status         int
	body           bytes.Buffer
	units, counted int
	truncated      bool
	cancel         context.CancelFunc
}

func (s server) send(req *http.Request) *captured {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	result := &captured{header: make(http.Header), cancel: cancel}
	s.dispatch.ServeHTTP(result, req.WithContext(ctx))
	if result.status == 0 {
		result.status = http.StatusOK
	}
	return result
}

func (w *captured) Header() http.Header { return w.header }

func (w *captured) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
}

func (w *captured) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.truncated {
		return 0, context.Canceled
	}
	before := w.body.Len()
	limit := maxResponseChars*utf8.UTFMax + utf8.UTFMax
	if before+len(p) > limit {
		p = p[:max(0, limit-before)]
		w.truncated = true
	}
	_, _ = w.body.Write(p)
	w.limitRunes()
	if w.truncated {
		w.cancel()
		return max(0, w.body.Len()-before), context.Canceled
	}
	return len(p), nil
}

func (w *captured) limitRunes() {
	data := w.body.Bytes()
	for w.counted < len(data) && utf8.FullRune(data[w.counted:]) {
		value, size := utf8.DecodeRune(data[w.counted:])
		w.units++
		if value > 0xffff {
			w.units++
		}
		if w.units > maxResponseChars {
			w.body.Truncate(w.counted)
			w.truncated = true
			return
		}
		w.counted += size
	}
}
