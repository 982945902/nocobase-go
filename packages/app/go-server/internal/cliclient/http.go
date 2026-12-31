package cliclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type answer struct {
	Data       any            `json:"data"`
	Meta       map[string]any `json:"meta,omitzero"`
	fieldOrder []string
}

func jsonReader(value any) *bytes.Reader {
	encoded, _ := json.Marshal(value)
	return bytes.NewReader(encoded)
}

func decodeJSON(raw []byte, dest any) error {
	// UseNumber preserves large IDs and API numbers through forwarding and output.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("unexpected content after JSON")
	}
	return nil
}

func (c *client) send(method string, target *url.URL, headers http.Header, body io.Reader, length int64, timeout time.Duration, exact bool, before func()) (*http.Response, func(), *failure) {
	ctx, cancel := context.WithTimeout(c.ctx, timeout)
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		cancel()
		return nil, nil, fail("INVALID_REQUEST", "Could not build the request.", exitValidation)
	}
	req.Header = headers
	if length >= 0 {
		req.ContentLength = length
	}
	for name, values := range headers {
		if !headerName.MatchString(name) {
			cancel()
			return nil, nil, fail("INVALID_REQUEST", "The request contains an invalid header name.", exitValidation)
		}
		for _, value := range values {
			if strings.IndexFunc(value, func(ch rune) bool { return ch < 32 && ch != '\t' || ch == 127 }) >= 0 {
				cancel()
				return nil, nil, fail("INVALID_REQUEST", "The request contains an invalid header value.", exitValidation)
			}
		}
	}
	if exact {
		// net/http can otherwise replay a write over a reused connection when it sees Idempotency-Key.
		req.GetBody = nil
		if req.Body == nil || req.Body == http.NoBody {
			req.Body = io.NopCloser(strings.NewReader(""))
			req.ContentLength = -1
		}
	}
	transport := *c.HTTPClient
	transport.Jar = nil
	transport.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if exact || !sameOrigin(target, next.URL) {
			return http.ErrUseLastResponse
		}
		if c.HTTPClient.CheckRedirect != nil {
			return c.HTTPClient.CheckRedirect(next, via)
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		return nil
	}
	if ctx.Err() != nil {
		cancel()
		return nil, nil, fail("NETWORK", "The request was canceled.", exitNetwork)
	}
	if before != nil {
		before()
	}
	res, err := transport.Do(req)
	if err != nil {
		cancel()
		// url.Error includes the full URL, which may contain signed ticket query parameters.
		if wrapped, ok := err.(*url.Error); ok {
			err = wrapped.Err
		}
		return nil, nil, fail("NETWORK", fmt.Sprintf("Could not reach %s://%s: %v", target.Scheme, target.Host, err), exitNetwork)
	}
	return res, func() { res.Body.Close(); cancel() }, nil
}

func (c *client) readResponse(res *http.Response, strict bool) (any, *failure) {
	return c.readWireResponse(res, strict, nil)
}

func (c *client) readWireResponse(res *http.Response, strict bool, rawOut *[]byte) (any, *failure) {
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		failure := fail("RESPONSE_READ_FAILED", "Could not read the server response.", exitGeneral)
		failure.Details = map[string]any{"httpStatus": res.StatusCode}
		return nil, failure
	}
	var decoded any
	if len(raw) != 0 && decodeJSON(raw, &decoded) != nil {
		if strict && res.StatusCode >= 200 && res.StatusCode < 300 {
			failure := fail("UNEXPECTED_RESPONSE", "The server returned invalid JSON; the request outcome is unknown.", exitGeneral)
			failure.Details = map[string]any{"httpStatus": res.StatusCode}
			return nil, failure
		}
		decoded = nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, c.apiFailure(res, decoded)
	}
	if rawOut != nil && decoded != nil {
		*rawOut = raw
	}
	return decoded, nil
}

func (c *client) apiFailure(res *http.Response, decoded any) *failure {
	message := fmt.Sprintf("%s %s answered %d", res.Request.Method, res.Request.URL.EscapedPath(), res.StatusCode)
	code, status := fmt.Sprintf("HTTP_%d", res.StatusCode), ""
	payload, _ := valueAt(decoded, "error").(map[string]any)
	if reason := textOf(payload["reason"]); reason != "" {
		code = reason
	}
	if detail := textOf(payload["message"]); detail != "" {
		message = detail
	}
	status = textOf(payload["status"])
	if reason, ok := valueAt(decoded, "error").(string); ok && reason != "" {
		code = strings.ToUpper(reason)
		message = reason
		if description := textOf(valueAt(decoded, "error_description")); description != "" {
			message = description
		}
	}
	if reason := textOf(valueAt(decoded, "code")); reason != "" && payload == nil {
		code = reason
	}
	if detail := textOf(valueAt(decoded, "message")); detail != "" && payload == nil {
		message = detail
	}
	exit := exitFor(res.StatusCode, code, status)
	failure := fail(code, message, exit)
	failure.httpStatus = res.StatusCode
	failure.Details = map[string]any{"httpStatus": res.StatusCode}
	if status != "" {
		failure.Details["status"] = status
	}
	if fields, _ := payload["fieldViolations"].([]any); len(fields) != 0 {
		failure.Details["fieldViolations"] = fields
	}
	if metadata, ok := payload["metadata"]; ok {
		failure.Details["metadata"] = metadata
	}
	if hints, valid := apiSuggestions(payload["metadata"]); valid {
		failure.Suggestions = hints
	} else if code == "UNAUTHENTICATED" || code == "CLI_UNAUTHENTICATED" || code == "AUTHENTICATION_REQUIRED" {
		failure.Suggestions = []suggestion{{Message: fmt.Sprintf("Sign in again with `%s login --server <url>`.", c.Bin)}}
	}
	return failure
}

func apiSuggestions(metadata any) ([]suggestion, bool) {
	values, ok := valueAt(metadata, "suggestions").([]any)
	if !ok {
		return nil, false
	}
	out := make([]suggestion, 0, len(values))
	for _, value := range values {
		message := textOf(valueAt(value, "message"))
		if message == "" {
			return nil, false
		}
		hint := suggestion{Message: message}
		entry, _ := value.(map[string]any)
		if run, has := entry["run"]; has {
			command := textOf(valueAt(run, "command"))
			args, ok := valueAt(run, "args").([]any)
			if command == "" || !ok {
				return nil, false
			}
			hint.Run = &suggestedRun{Command: command, Args: make([]string, 0, len(args))}
			for _, value := range args {
				arg, ok := value.(string)
				if !ok {
					return nil, false
				}
				hint.Run.Args = append(hint.Run.Args, arg)
			}
		}
		out = append(out, hint)
	}
	return out, true
}

func exitFor(httpStatus int, code, status string) int {
	switch code {
	case "FEATURE_REQUIRED":
		return exitValidation
	case "PROTOCOL_UNSUPPORTED":
		return exitAuth
	}
	switch status {
	case "INVALID_ARGUMENT":
		return exitValidation
	case "FAILED_PRECONDITION", "ALREADY_EXISTS", "ABORTED":
		return exitConflict
	case "UNAUTHENTICATED", "PERMISSION_DENIED":
		return exitAuth
	case "NOT_FOUND":
		return exitNotFound
	case "":
	default:
		return exitGeneral
	}
	switch httpStatus {
	case 400:
		return exitValidation
	case 401, 403:
		return exitAuth
	case 404:
		return exitNotFound
	case 409:
		return exitConflict
	default:
		if httpStatus >= 500 {
			return exitNetwork
		}
		return exitGeneral
	}
}

func (c *client) sessionRequest(s *session, method, route string, value any, strict bool) (any, *failure) {
	target, err := requestURL(s.server, route, false)
	if err != nil {
		return nil, err
	}
	return c.jsonRequest(method, target, s.headers(), value, strict)
}

func (c *client) jsonRequest(method string, target *url.URL, headers http.Header, value any, strict bool) (any, *failure) {
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set("Accept", "application/json")
	var body io.Reader
	if value != nil {
		body = jsonReader(value)
		headers.Set("Content-Type", "application/json")
	}
	res, done, err := c.send(method, target, headers, body, -1, requestTimeout, false, nil)
	if err != nil {
		return nil, err
	}
	defer done()
	return c.readResponse(res, strict)
}

func textOf(value any) string { text, _ := value.(string); return text }

func valueAt(value any, path string) any {
	for _, part := range strings.Split(path, ".") {
		switch node := value.(type) {
		case map[string]any:
			value = node[part]
		case []any:
			if part != "length" {
				return nil
			}
			value = len(node)
		default:
			return nil
		}
	}
	return value
}
