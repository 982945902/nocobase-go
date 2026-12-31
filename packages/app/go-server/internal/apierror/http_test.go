package apierror

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestServeMuxRoutingErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.PathValue("id"))
	})
	mux.HandleFunc("POST /api/items/{id}", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "own 404", http.StatusNotFound)
	})
	mux.HandleFunc("GET /api/tree/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := ServeMux(mux)
	for _, tc := range []struct {
		method, path, reason, allow string
		code                        int
		status                      Status
	}{
		{"GET", "/api/missing?q=private", "ROUTE_NOT_FOUND", "", 404, NotFoundStatus},
		{"PATCH", "/api/items/7", "HTTP_405", "GET, HEAD, POST", 405, FailedPrecondition},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set(RequestIDHeader, "trace_7=ok.1")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			body := readError(t, w)
			if w.Code != tc.code || body.Code != tc.code || body.Status != tc.status || body.Reason != tc.reason || body.Domain != AppDomain {
				t.Fatalf("response %d %+v", w.Code, body)
			}
			if w.Header().Get("Allow") != tc.allow || w.Header().Get(RequestIDHeader) != "trace_7=ok.1" || body.RequestID != "trace_7=ok.1" {
				t.Fatalf("headers %v, request ID %q", w.Header(), body.RequestID)
			}
			if tc.code == 404 && body.Message != "No API route matches GET /api/missing." {
				t.Fatalf("not found message %q", body.Message)
			}
		})
	}
	for _, tc := range []struct {
		method, path, text string
		code               int
	}{
		{"GET", "/api/items/7", "7", 200},
		{"POST", "/api/items/7", "own 404\n", 404},
		{"HEAD", "/api/missing", "", 404},
		{"GET", "/api/tree", "", 0},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if tc.code == 0 {
				if w.Code < 300 || w.Code > 399 || w.Header().Get("Location") != "/api/tree/" {
					t.Fatalf("redirect %d %v", w.Code, w.Header())
				}
			} else if w.Code != tc.code || w.Body.String() != tc.text {
				t.Fatalf("response %d %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestMiddlewareHeaders(t *testing.T) {
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	handler := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := RequestID(r)
		if first != RequestID(r) {
			t.Fatal("request ID changed within the handler")
		}
		w.Header().Set("X-Route-Request-Id", first)
		w.Header().Set(RequestIDHeader, "route-override")
		w.Header().Set(contentTypeOptionsHeader, "custom")
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, incoming := range [][]string{nil, {"a b<script>"}, {strings.Repeat("x", 256)}, {"first", "second"}} {
		r := httptest.NewRequest(http.MethodGet, "/api/ok", nil)
		for _, value := range incoming {
			r.Header.Add(RequestIDHeader, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		id := w.Header().Get(RequestIDHeader)
		if w.Code != 204 || !uuid.MatchString(id) || id != w.Header().Get("X-Route-Request-Id") || w.Header().Get(contentTypeOptionsHeader) != "custom" {
			t.Fatalf("response %d %v", w.Code, w.Header())
		}
	}
}

func TestWritePublicAndOpaqueErrors(t *testing.T) {
	t.Run("localized public error", func(t *testing.T) {
		w := httptest.NewRecorder()
		w.Header().Set("Retry-After", "10")
		r := httptest.NewRequest(http.MethodPost, "/api/upload", nil)
		Write(w, r, fmt.Errorf("upload: %w", New(Options{
			Status: InvalidArgument, Reason: "PAYLOAD_TOO_LARGE", Domain: "uploads",
			Message: "Upload exceeded the limit.", HTTPStatus: 413,
			LocalizedMessage: &LocalizedMessage{Locale: "zh-CN", Message: "上传文件过大。"},
			Metadata:         map[string]any{},
		})))
		body := readError(t, w)
		if w.Code != 413 || body.Message != "Upload exceeded the limit." || body.LocalizedMessage == nil || body.LocalizedMessage.Locale != "zh-CN" || body.LocalizedMessage.Message != "上传文件过大。" || body.Metadata == nil || w.Header().Get("Retry-After") != "10" {
			t.Fatalf("response %d %v %+v", w.Code, w.Header(), body)
		}
	})
	t.Run("validation paths", func(t *testing.T) {
		err := InvalidInput([]InputIssue{
			{Path: []any{"items", PathKey{Key: 2}, "name"}, Message: "Required.", Code: "invalid_type"},
			{Message: "Expected object."},
		})
		w := httptest.NewRecorder()
		Write(w, httptest.NewRequest(http.MethodPost, "/api/items", nil), err)
		body := readError(t, w)
		want := []FieldViolation{{Field: "items.2.name", Description: "Required.", Reason: "invalid_type"}, {Description: "Expected object."}}
		if w.Code != 400 || body.Reason != "INVALID_INPUT" || !reflect.DeepEqual(body.FieldViolations, want) {
			t.Fatalf("response %d %+v", w.Code, body)
		}
	})
	t.Run("repository refusal", func(t *testing.T) {
		w := httptest.NewRecorder()
		Write(w, httptest.NewRequest(http.MethodPost, "/api/items", nil), repositoryFailure(InvalidArgument))
		body := readError(t, w)
		want := []FieldViolation{{Field: "items.2", Description: "repository details", Reason: "FAILURE"}}
		if w.Code != 400 || !reflect.DeepEqual(body.FieldViolations, want) || !reflect.DeepEqual(body.Metadata["path"], []any{"items", float64(2)}) {
			t.Fatalf("response %d %+v", w.Code, body)
		}
	})
	for _, err := range []error{
		errors.New("private error"), repositoryFailure(Internal),
		New(Options{Status: InvalidArgument, Reason: "BAD_METADATA", Message: "private error", Metadata: map[string]any{"bad": make(chan int)}}),
	} {
		w := httptest.NewRecorder()
		handler := Middleware(HandlerFunc(func(http.ResponseWriter, *http.Request) error { return err }))
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/failure", nil))
		body := readError(t, w)
		if w.Code != 500 || body.Reason != "INTERNAL_ERROR" || body.Message != "Internal server error." || body.Metadata != nil || body.RequestID != w.Header().Get(RequestIDHeader) {
			t.Fatalf("response %d %+v", w.Code, body)
		}
	}
}

func TestRecognizeHTTPError(t *testing.T) {
	for _, tc := range []struct {
		err            error
		status         Status
		reason, domain string
		code           int
	}{
		{fmt.Errorf("wrapped: %w", deniedError{}), PermissionDenied, "AUTHORIZATION_DENIED", "authorization", 403},
		{NewHTTP(415, "Use JSON."), InvalidArgument, "HTTP_415", AppDomain, 415},
		{NewHTTP(503, "Try again."), Unavailable, "HTTP_503", AppDomain, 503},
	} {
		body := ToError(tc.err).Payload("")
		if body.Code != tc.code || body.Status != tc.status || body.Reason != tc.reason || body.Domain != tc.domain {
			t.Errorf("error %v: got %+v", tc.err, body)
		}
	}
}

type deniedError struct{}

func (deniedError) Error() string       { return "Not yours." }
func (deniedError) HTTPStatus() int     { return 403 }
func (deniedError) ErrorReason() string { return "AUTHORIZATION_DENIED" }
func (deniedError) ErrorDomain() string { return "authorization" }

func TestPanicBeforeCommit(t *testing.T) {
	w := httptest.NewRecorder()
	Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("private failure")
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/failure", nil))
	body := readError(t, w)
	if w.Code != 500 || body.Reason != "INTERNAL_ERROR" || body.Message != "Internal server error." {
		t.Fatalf("response %d %+v", w.Code, body)
	}
}

type repositoryFailure Status

func (repositoryFailure) Error() string { return "repository details" }

func (e repositoryFailure) RepositoryErrorFields() (string, string, []any, map[string]any) {
	return string(e), "FAILURE", []any{"items", 2}, map[string]any{"column": "items"}
}

func readError(t *testing.T, w *httptest.ResponseRecorder) Payload {
	t.Helper()
	if w.Header().Get("Content-Type") != "application/json" || w.Header().Get(contentTypeOptionsHeader) != "nosniff" {
		t.Fatalf("expected standard API headers, got %v", w.Header())
	}
	var body Body
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid API envelope %q: %v", w.Body.String(), err)
	}
	return body.Error
}
