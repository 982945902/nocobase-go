package apilimits

import (
	"io"
	"net/http"
	"net/http/httptest"
	"nocobase.local/server/internal/apierror"
	"strings"
	"testing"
	"time"
)

func TestTimeoutAndStreaming(t *testing.T) {
	release := make(chan struct{})
	done := make(chan struct{})
	h := apierror.Middleware(Limits{timeout: 20 * time.Millisecond}.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/stream" {
			w.(http.Flusher).Flush()
			time.Sleep(40 * time.Millisecond)
			if err := r.Context().Err(); err != nil {
				t.Errorf("stream context canceled after first flush: %v", err)
			}
			w.Write([]byte("stream"))
			return
		}
		<-release
		defer close(done)
		w.Header().Set("Late", "ignored")
		w.Write([]byte("late"))
	})))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/slow", nil))
	close(release)
	<-done
	if w.Code != 503 || !strings.Contains(w.Body.String(), "REQUEST_TIMEOUT") || w.Header().Get("Late") != "" {
		t.Fatal(w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/stream", nil))
	if w.Code != 200 || w.Body.String() != "stream" || !w.Flushed {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestRate(t *testing.T) {
	h := apierror.Middleware(Limits{max: 1, window: time.Minute}.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })))
	for i, path := range []string{"/api/healthz", "/api/a", "/api/b", "/api/healthz"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Request-Id", "fixed")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if i == 2 {
			if w.Code != 429 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"requestId":"fixed"`) {
				t.Fatal(w.Code, w.Body.String())
			}
		} else if w.Code != 204 {
			t.Fatal(w.Code)
		}
	}
}
func TestBody(t *testing.T) {
	for _, n := range []int{1, 1025, 2 << 20} {
		for _, extra := range []int{0, 1} {
			for _, chunked := range []bool{false, true} {
				body := strings.Repeat("a", n+extra)
				req := httptest.NewRequest("POST", "/api/upload", strings.NewReader(body))
				if chunked {
					req.ContentLength = -1
				}
				h := Limits{body: int64(n)}.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if extra != 0 {
						t.Fatal("oversize body dispatched")
					}
					io.Copy(w, r.Body)
				}))
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if extra == 0 && w.Body.String() != body || extra != 0 && (w.Code != 413 || !strings.Contains(w.Body.String(), "BODY_TOO_LARGE")) {
					t.Fatalf("size=%d, extra=%d, chunked=%t: %d", n, extra, chunked, w.Code)
				}
			}
		}
	}
}

func TestFixedWindows(t *testing.T) {
	l, err := Resolve(map[string]any{"bodyLimit": "0.5 KB", "timeout": "0.15s", "rateLimit": map[string]any{"max": 1, "window": "1.2s"}})
	if err != nil || l.body != 512 || l.timeout != 150*time.Millisecond {
		t.Fatal(l, err)
	}
	c := counter{byHost: map[string]*window{}}
	now := time.Unix(1234, 0)
	if c.retry("a", l, now) != 0 || c.retry("a", l, now) != 2 || c.retry("b", l, now) != 0 || c.retry("a", l, now.Add(l.window)) != 0 {
		t.Fatal("wrong client or expiry boundary")
	}
}
