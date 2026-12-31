package session

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"time"

	"nocobase.local/server/internal/apierror"
)

type contextKey struct{}

// FromContext returns the session when the application's session middleware is enabled.
func FromContext(ctx context.Context) *Request {
	value, _ := ctx.Value(contextKey{}).(*Request)
	return value
}

// BindRequestContext binds the existing session to a cancellable handler context.
// Call it before dispatching the handler, while the middleware still owns the request.
func BindRequestContext(ctx context.Context) {
	if s := FromContext(ctx); s != nil {
		s.ctx = ctx
	}
}

func (m *Manager) Middleware(next http.Handler) http.Handler {
	if !m.settings.Enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := m.NewRequest(r.Context(), requestCookie(r, m.settings.Cookie.Name), time.Now())
		r = r.WithContext(context.WithValue(r.Context(), contextKey{}, s))
		out := &responseWriter{ResponseWriter: w, session: s, request: r}
		defer m.scheduleCleanup()
		next.ServeHTTP(out, r)
		out.persist()
	})
}

type responseWriter struct {
	http.ResponseWriter
	session   *Request
	request   *http.Request
	committed bool
	err       error
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) persist() error {
	if w.committed {
		return w.err
	}
	w.committed = true
	result, err := w.session.persist()
	if err != nil {
		w.err = err
		w.Header().Del("Content-Length")
		apierror.Write(w.ResponseWriter, w.request, err)
	} else if result != nil {
		http.SetCookie(w.ResponseWriter, w.session.manager.settings.Cookie.makeCookie(result.value, result.maxAge))
	}
	return err
}

func (w *responseWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.persist() == nil {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *responseWriter) Write(body []byte) (int, error) {
	if err := w.persist(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(body)
}

func (w *responseWriter) Flush() { _ = w.FlushError() }

func (w *responseWriter) FlushError() error {
	if err := w.persist(); err != nil {
		return err
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if err := w.persist(); err != nil {
		return nil, nil, err
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
