package apilimits

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/session"
)

func TestDeadlineDiscardsSessionWhileHandlerRuns(t *testing.T) {
	manager, err := session.New(config.Config{SecretKeys: []config.SecretKey{{
		Version: 1, Key: "synthetic-deadline-test-key-material-at-least-32-bytes",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	seed := httptest.NewRecorder()
	manager.Middleware(deadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := session.FromContext(r.Context()).Set("state", "seed"); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}), time.Second)).ServeHTTP(seed, httptest.NewRequest(http.MethodGet, "/api/session", nil))
	cookies := seed.Result().Cookies()
	if seed.Code != http.StatusNoContent || len(cookies) != 1 {
		t.Fatalf("session seed status = %d, cookie count = %d", seed.Code, len(cookies))
	}

	finished := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	h := deadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		active := session.FromContext(r.Context())
		pending := []int{0}
		if err := active.Set("pending", pending); err != nil {
			t.Error(err)
			return
		}
		// Keep changing an aliased session value across the outer writer's
		// timeout response, where it would otherwise be marshaled for storage.
		for {
			select {
			case <-release:
				if err := context.Cause(r.Context()); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("handler context cause = %v", err)
				}
				if err := active.Set("state", "late"); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("late session set error = %v", err)
				}
				if err := active.Destroy(); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("late session destroy error = %v", err)
				}
				if _, err := w.Write([]byte("late")); !errors.Is(err, http.ErrHandlerTimeout) {
					t.Errorf("late write error = %v", err)
				}
				return
			default:
				pending[0]++
				runtime.Gosched()
			}
		}
	}), 100*time.Millisecond)
	server := httptest.NewServer(manager.Middleware(h))
	defer server.Close()
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(cookies[0])
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "REQUEST_TIMEOUT") || len(res.Cookies()) != 0 {
		t.Fatalf("timeout response status = %d, cookies = %d, body = %s, error = %v", res.StatusCode, len(res.Cookies()), body, err)
	}
	unblock()
	awaitSignal(t, finished, "late session handler")

	check := httptest.NewRequest(http.MethodGet, "/api/session", nil)
	check.AddCookie(cookies[0])
	manager.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, err := session.FromContext(r.Context()).Get()
		if err != nil || data["state"] != "seed" || data["pending"] != nil {
			t.Errorf("stored data after timeout = %v, error = %v", data, err)
		}
	})).ServeHTTP(httptest.NewRecorder(), check)
}

func TestDeadlineInterruptsIncompleteUpload(t *testing.T) {
	finished := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(deadline(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		defer close(finished)
		if _, err := io.ReadFull(r.Body, make([]byte, 8)); err == nil {
			t.Error("incomplete upload read succeeded")
		}
		<-release
		if _, err := r.Body.Read(make([]byte, 1)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("late body read error = %v", err)
		}
		if err := r.Body.Close(); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("late body close error = %v", err)
		}
	}), 100*time.Millisecond))
	defer server.Close()
	defer unblock()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST /api/upload HTTP/1.1\r\nHost: %s\r\nContent-Length: 8\r\n\r\nx", server.Listener.Addr()); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || res.StatusCode != http.StatusServiceUnavailable || !res.Close || !strings.Contains(string(body), "REQUEST_TIMEOUT") {
		t.Fatalf("upload response status = %d, close = %t, body = %s, error = %v", res.StatusCode, res.Close, body, err)
	}
	unblock()
	awaitSignal(t, finished, "late upload handler")
}

func TestDeadlineReturnsOnClientCancellation(t *testing.T) {
	started := make(chan struct{})
	returned := make(chan struct{})
	finished := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	h := deadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		close(started)
		<-r.Context().Done()
		<-release
		if err := context.Cause(r.Context()); !errors.Is(err, context.Canceled) {
			t.Errorf("client cancellation cause = %v", err)
		}
		if _, err := w.Write([]byte("late")); !errors.Is(err, http.ErrHandlerTimeout) {
			t.Errorf("write after client cancellation = %v", err)
		}
	}), time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	defer unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/wait", nil)
	if err != nil {
		t.Fatal(err)
	}
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		res, err := server.Client().Do(req)
		if res != nil {
			_ = res.Body.Close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled client request error = %v", err)
		}
	}()
	awaitSignal(t, started, "request start")
	cancel()
	awaitSignal(t, returned, "outer middleware return")
	unblock()
	awaitSignal(t, finished, "canceled handler return")
	awaitSignal(t, clientDone, "client return")
}

func TestDeadlineLetsCommittedStreamFollowClientLifetime(t *testing.T) {
	const timeout = 100 * time.Millisecond
	firstWrite := make(chan struct{})
	canceled := make(chan struct{})
	returned := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	h := deadline(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		close(firstWrite)
		<-r.Context().Done()
		if err := context.Cause(r.Context()); !errors.Is(err, context.Canceled) {
			t.Errorf("committed stream context cause = %v", err)
		}
		close(canceled)
		<-release
	}), timeout)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || res.StatusCode != http.StatusOK || line != "first\n" {
		t.Fatalf("first stream write status = %d, line = %q, error = %v", res.StatusCode, line, err)
	}
	awaitSignal(t, firstWrite, "first flush")
	select {
	case <-canceled:
		t.Fatal("first-write timeout canceled a committed stream")
	case <-time.After(2 * timeout):
	}
	cancel()
	awaitSignal(t, canceled, "stream client cancellation")
	select {
	case <-returned:
		t.Fatal("deadline returned while the committed handler still owned the writer")
	default:
	}
	unblock()
	awaitSignal(t, returned, "committed handler return")
}

func awaitSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}
