package apilimits

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/session"
)

// Only the winner of the first-write/deadline race may touch the underlying writer.
type response struct {
	dst     http.ResponseWriter
	header  http.Header
	ctx     context.Context
	claimed atomic.Bool
	started bool
}

func (w *response) Header() http.Header {
	if w.started {
		return w.dst.Header()
	}
	return w.header
}
func (w *response) WriteHeader(status int) {
	if w.ctx.Err() != nil || !w.claimed.CompareAndSwap(false, true) {
		return
	}
	w.started = true
	dst := w.dst.Header()
	clear(dst)
	for k, v := range w.header {
		dst[k] = v
	}
	w.dst.WriteHeader(status)
}
func (w *response) Write(data []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if !w.started {
		return 0, http.ErrHandlerTimeout
	}
	return w.dst.Write(data)
}
func (w *response) FlushError() error {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	if !w.started {
		return http.ErrHandlerTimeout
	}
	return http.NewResponseController(w.dst).Flush()
}
func (w *response) Flush() { _ = w.FlushError() }

type requestBody struct {
	body io.ReadCloser
	ctx  context.Context
}

func (b requestBody) Read(p []byte) (int, error) {
	if err := context.Cause(b.ctx); err != nil {
		return 0, err
	}
	return b.body.Read(p)
}

func (b requestBody) Close() error {
	if err := context.Cause(b.ctx); err != nil {
		return err
	}
	return b.body.Close()
}

func deadline(next http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(dst http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			next.ServeHTTP(dst, r)
			return
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		w := &response{dst: dst, header: dst.Header().Clone(), ctx: ctx}
		done := make(chan any, 1)
		session.BindRequestContext(ctx)
		req := r.Clone(ctx)
		hasBody := req.Body != nil && req.Body != http.NoBody
		if hasBody {
			req.Body = requestBody{body: req.Body, ctx: ctx}
		}
		go func() {
			defer func() { done <- recover() }()
			next.ServeHTTP(w, req)
			if !w.started {
				w.WriteHeader(http.StatusOK)
			}
		}()
		timedOut := false
		select {
		case failure := <-done:
			if failure != nil {
				panic(failure)
			}
			return
		case <-timer.C:
			timedOut = r.Context().Err() == nil
		case <-r.Context().Done():
		}
		if !w.claimed.CompareAndSwap(false, true) {
			if failure := <-done; failure != nil {
				panic(failure)
			}
			return
		}
		if timedOut {
			cancel(context.DeadlineExceeded)
		} else {
			cancel(context.Cause(r.Context()))
		}
		if hasBody {
			// Interrupt any in-flight read and prevent HTTP/1 from draining
			// the unread upload before sending the response.
			_ = http.NewResponseController(dst).SetReadDeadline(time.Now())
			if r.ProtoMajor == 1 {
				dst.Header().Set("Connection", "close")
			}
		}
		if timedOut {
			apierror.Write(dst, r, apierror.New(apierror.Options{Status: apierror.Unavailable, Reason: "REQUEST_TIMEOUT", Domain: apierror.AppDomain, Message: fmt.Sprintf("The request was not handled within %d ms.", timeout.Milliseconds())}))
		}
	})
}
