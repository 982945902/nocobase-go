package apierror

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
)

const (
	RequestIDHeader          = "X-Request-Id"
	contentTypeOptionsHeader = "X-Content-Type-Options"
)

type requestIDKey struct{}

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_=.-]+$`)

// RequestID returns the request's correlation ID. Middleware initializes it
// once so that loggers, handlers, and error responses all see the same value.
func RequestID(r *http.Request) string {
	if id, ok := r.Context().Value(requestIDKey{}).(string); ok {
		return id
	}
	values := r.Header.Values(RequestIDHeader)
	if len(values) == 1 && len(values[0]) <= 255 && requestIDPattern.MatchString(values[0]) {
		return values[0]
	}
	var uuid [16]byte
	rand.Read(uuid[:]) // crypto/rand.Read fills the buffer or terminates the process.
	uuid[6] = uuid[6]&0x0f | 0x40
	uuid[8] = uuid[8]&0x3f | 0x80
	var encoded [36]byte
	hex.Encode(encoded[:8], uuid[:4])
	hex.Encode(encoded[9:13], uuid[4:6])
	hex.Encode(encoded[14:18], uuid[6:8])
	hex.Encode(encoded[19:23], uuid[8:10])
	hex.Encode(encoded[24:], uuid[10:])
	encoded[8], encoded[13], encoded[18], encoded[23] = '-', '-', '-', '-'
	return string(encoded[:])
}

// Write renders an error using the public JSON envelope. Unknown errors and
// errors whose metadata cannot be serialized both become opaque 500s.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	id := RequestID(r)
	api := ToError(err)
	body, marshalErr := json.Marshal(Body{Error: api.Payload(id)})
	if marshalErr != nil {
		api = internalError(marshalErr)
		body, _ = json.Marshal(Body{Error: api.Payload(id)})
	}

	header := w.Header()
	setHeaders(header, id)
	header.Del("Content-Length")
	header.Del("Content-Encoding")
	header.Set("Content-Type", "application/json")
	w.WriteHeader(api.HTTPStatus())
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// NotFound answers a request for which there is no API route.
func NotFound(w http.ResponseWriter, r *http.Request) {
	Write(w, r, New(Options{
		Status: NotFoundStatus, Reason: "ROUTE_NOT_FOUND", Domain: AppDomain,
		Message: fmt.Sprintf("No API route matches %s %s.", r.Method, r.URL.EscapedPath()),
	}))
}

// MethodNotAllowed answers a route mismatch and keeps any existing Allow header
// when the router supplies no methods here.
func MethodNotAllowed(w http.ResponseWriter, r *http.Request, methods ...string) {
	if len(methods) != 0 {
		w.Header().Set("Allow", strings.Join(methods, ", "))
	}
	Write(w, r, NewHTTP(http.StatusMethodNotAllowed, http.StatusText(http.StatusMethodNotAllowed)))
}

// HandlerFunc adapts an error-returning route. Return failures before writing
// the response so the adapter can choose its status and body.
func HandlerFunc(handler func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := handler(w, r); err != nil {
			Write(w, r, err)
		}
	}
}

// Middleware applies API response headers and handles panics before the
// response is committed. Install it at the boundary of the API router.
func Middleware(next http.Handler) http.Handler {
	return withMiddleware(next, nil)
}

// ServeMux applies Middleware and translates only the routing misses of a
// standard-library ServeMux to JSON. The mux sets Allow and path values itself.
func ServeMux(mux *http.ServeMux) http.Handler {
	return withMiddleware(mux, mux)
}

func withMiddleware(next http.Handler, mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := RequestID(r)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		writer := &responseWriter{ResponseWriter: w, request: r, mux: mux, id: id}
		w.Header().Set(RequestIDHeader, id)
		defer func() {
			if failure := recover(); failure != nil {
				if writer.committed || failure == http.ErrAbortHandler {
					panic(failure)
				}
				err, _ := failure.(error)
				Write(writer, r, err)
			}
			if !writer.committed {
				setHeaders(w.Header(), id)
			}
		}()
		next.ServeHTTP(writer, r)
	})
}

func setHeaders(header http.Header, id string) {
	header.Set(RequestIDHeader, id)
	if _, ok := header[contentTypeOptionsHeader]; !ok {
		header.Set(contentTypeOptionsHeader, "nosniff")
	}
}

type responseWriter struct {
	http.ResponseWriter
	request     *http.Request
	mux         *http.ServeMux
	id          string
	committed   bool
	discardBody bool
}

func (w *responseWriter) WriteHeader(code int) {
	if w.committed {
		return
	}
	setHeaders(w.Header(), w.id)
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.committed = true
	if w.mux != nil && w.request.Pattern == "" &&
		(code == http.StatusNotFound || code == http.StatusMethodNotAllowed) {
		// The legacy mux can leave Pattern empty even for a registered route.
		if _, pattern := w.mux.Handler(w.request); pattern == "" {
			w.discardBody = true
			if code == http.StatusNotFound {
				NotFound(w.ResponseWriter, w.request)
			} else {
				MethodNotAllowed(w.ResponseWriter, w.request)
			}
			return
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(data []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	if w.discardBody {
		return len(data), nil
	}
	return w.ResponseWriter.Write(data)
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) FlushError() error {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Flush() { _ = w.FlushError() }

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, traffic, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.committed = true
	}
	return conn, traffic, err
}
