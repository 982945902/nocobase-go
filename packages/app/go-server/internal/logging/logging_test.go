package logging

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
)

func records(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var entries []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var entry map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatalf("invalid record: %v: %s", err, scanner.Bytes())
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestNamedLoggersAndRedaction(t *testing.T) {
	var console bytes.Buffer
	p, err := New(Options{Config: Config{
		Loggers:      map[string]NamedConfig{"database": {LoggerConfig: LoggerConfig{Level: "warn"}}},
		LoggerConfig: LoggerConfig{Redact: json.RawMessage(`{"paths":["extra[*].email","meta[\"private.note\"]"],"remove":true}`)},
		CustomLevels: map[string]int{"notice": 35},
	}, AppID: "main", ConsoleWriter: &console})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	child := p.Logger("database").With("requestId", "request-9").WithGroup("meta")
	child.Info("hidden initially")
	if err := p.SetLevel("trace", "database"); err != nil {
		t.Fatal(err)
	}
	child.Log(context.Background(), LevelTrace, "visible trace", "private.note", "private-person", "user", "allowed")
	if err := p.SetLevel("notice"); err != nil {
		t.Fatal(err)
	}
	child.Info("hidden by global override")
	p.Logger("future").Info("hidden on future logger")
	notice, ok := p.Level("notice")
	if !ok {
		t.Fatal("custom level is unavailable")
	}
	p.Logger().Log(context.Background(), notice, `login endpoint=https://bob:pass-at-url@example.com password='hidden-message'`,
		"extra", []map[string]any{{"email": "hidden-email", "userId": "visible-user"}},
		"payload", struct{ RefreshToken string }{RefreshToken: "hidden-token"},
		"err", fmt.Errorf("authenticate: %w", errors.New(`decode {"ok":true,"Authorization":"Bearer hidden-auth"}`)))
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	child.Error("hidden after close")
	entries := records(t, console.Bytes())
	if len(entries) != 2 || entries[0]["level"] != float64(10) || entries[1]["level"] != float64(35) {
		t.Fatalf("unexpected output %s", console.Bytes())
	}
	if entries[0]["requestId"] != "request-9" || entries[0]["appId"] != "main" || entries[0]["logger"] != "database" || entries[0]["meta"].(map[string]any)["user"] != "allowed" {
		t.Fatalf("missing named logger context: %v", entries[0])
	}
	for _, secret := range []string{"private-person", "pass-at-url", "hidden-message", "hidden-email", "hidden-token", "hidden-auth"} {
		if strings.Contains(console.String(), secret) {
			t.Fatalf("sensitive value leaked: %q in %s", secret, console.Bytes())
		}
	}
}

func TestJournalRotationRetentionRestartAndPretty(t *testing.T) {
	dir := t.TempDir()
	var console bytes.Buffer
	now := time.Now().UTC()
	old := filepath.Join(dir, "old.log")
	if err := os.WriteFile(old, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, now.AddDate(0, 0, -8), now.AddDate(0, 0, -8)); err != nil {
		t.Fatal(err)
	}
	options := Options{Directory: dir, AppID: "main", ConsoleWriter: &console, Config: Config{
		File:    FileConfig{MaxFileSizeMB: new(475.0 / (1024 * 1024)), MaxTotalSizeMB: new(1024.0 / (1024 * 1024))},
		Console: ConsoleConfig{Pretty: new(true), Color: new(false)},
	}}
	create := func() *Provider {
		p, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time { return now }
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	p := create()
	p.Logger().Info(strings.Repeat("a", 180))
	p.Logger().Info(strings.Repeat("b", 180))
	p.Logger("request").Info("GET /api/items 200 completed", "requestId", "uuid", "req", map[string]any{"method": "GET"}, "durationMs", int64(7))
	_ = p.Close()
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired log was retained: %v", err)
	}
	p = create()
	p.Logger().Info("resumed")
	date := now.Format("2006-01-02")
	part0, err := os.ReadFile(filepath.Join(dir, "app."+date+".000000.log"))
	if err != nil || !bytes.Contains(part0, []byte(strings.Repeat("a", 180))) {
		t.Fatalf("first segment: %s %v", part0, err)
	}
	part1, err := os.ReadFile(filepath.Join(dir, "app."+date+".000001.log"))
	if err != nil || len(records(t, part1)) != 2 || !bytes.Contains(part1, []byte("resumed")) {
		t.Fatalf("second segment did not resume: %s %v", part1, err)
	}
	requestJournal, err := os.ReadFile(filepath.Join(dir, "request."+date+".000000.log"))
	if err != nil || !bytes.Contains(requestJournal, []byte(`"requestId":"uuid"`)) {
		t.Fatalf("request journal lacks complete context: %s %v", requestJournal, err)
	}
	if !strings.Contains(console.String(), "INFO [main/request] GET /api/items 200 completed 7ms") || strings.Contains(console.String(), "uuid") {
		t.Fatalf("unexpected pretty output %s", console.Bytes())
	}
	now = now.AddDate(0, 0, 1)
	p.Logger().Info("next UTC day")
	if _, err := os.Stat(filepath.Join(dir, "app."+now.Format("2006-01-02")+".000000.log")); err != nil {
		t.Fatal(err)
	}
}

func TestJournalSymlinkAndOversizeRecord(t *testing.T) {
	var console, diagnostics bytes.Buffer
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "app." + time.Now().UTC().Format("2006-01-02") + ".000000.log"
	if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	p, err := New(Options{Directory: dir, ConsoleWriter: &console, ErrorWriter: &diagnostics})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	p.Logger().Error("oversize", "requestId", "r1", "payload", strings.Repeat("界", maxLine), "err", errors.New("connection closed"))
	p.Logger().Error("still available")
	entries := records(t, console.Bytes())
	if len(entries) != 2 || entries[0]["truncated"] != true || entries[0]["requestId"] != "r1" || entries[0]["err"].(map[string]any)["message"] != "connection closed" {
		t.Fatalf("oversized record lost diagnostics: %v", entries)
	}
	if contents, err := os.ReadFile(target); err != nil || string(contents) != "original" {
		t.Fatalf("log followed a symlink: %q %v", contents, err)
	}
	if strings.Count(diagnostics.String(), "Log file output failed") != 1 {
		t.Fatalf("expected deduplicated destination failure: %s", diagnostics.Bytes())
	}
}

func TestRequestContextStreamingUpgradeAndPrivacy(t *testing.T) {
	var console bytes.Buffer
	p, err := New(Options{ConsoleWriter: &console, Config: Config{LoggerConfig: LoggerConfig{Level: "debug"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/assets/{token}", func(w http.ResponseWriter, r *http.Request) {
		FromContext(r.Context()).Info("scoped", "work", "asset")
		p.Logger("assets").InfoContext(r.Context(), "named scoped")
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "body")
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: streamed\n\n")
		w.(http.Flusher).Flush()
	})
	mux.HandleFunc("GET /api/upgrade", func(w http.ResponseWriter, _ *http.Request) {
		conn, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()
		_, _ = buffer.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: example\r\n\r\n")
		_ = buffer.Flush()
	})
	mux.HandleFunc("GET /api/panic", func(http.ResponseWriter, *http.Request) {
		panic(errors.New("token=panic-secret-value"))
	})
	router := apierror.Middleware(p.Middleware(mux, RequestOptions{RoutePattern: func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		return pattern
	}}))
	r := httptest.NewRequest("GET", "/api/assets/hidden-route-value?limit=50&offset=0&code=hidden-oauth&label=too.long.to.keep", nil)
	r.Header.Set("Referer", "https://website.example/private-path?password=hidden-referrer")
	r.Header.Set("Cookie", "id=hidden-cookie")
	r.Header.Set("X-Nocobase-Run-Token", "hidden-run-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	httpID := w.Header().Get(apierror.RequestIDHeader)
	entries := records(t, console.Bytes())
	if w.Code != 400 || w.Body.String() != "body" || len(entries) != 4 || httpID == "" {
		t.Fatalf("response or log records changed: %v %s", w, console.Bytes())
	}
	for _, entry := range entries {
		if entry["requestId"] != httpID {
			t.Fatalf("unmatched correlation ID: %v", entry)
		}
	}
	completion := entries[3]["req"].(map[string]any)
	if completion["path"] != "/api/assets/{token}" || completion["params"].(map[string]any)["token"] != redacted || completion["query"].(map[string]any)["limit"] != "50" || completion["headers"].(map[string]any)["referer"] != "https://website.example" || completion["caller"] != "agentRun" || entries[3]["res"].(map[string]any)["contentLength"] != float64(4) {
		t.Fatalf("unexpected request context: %s", console.Bytes())
	}
	if strings.Contains(console.String(), "hidden-") || strings.Contains(console.String(), "/private-path") {
		t.Fatalf("private request data leaked: %s", console.Bytes())
	}
	previous := console.Len()
	for _, path := range []string{"/api/healthz", "/assets/client.js"} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}
	if console.Len() != previous {
		t.Fatal("health and asset requests should be skipped")
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/events", nil))
	if !w.Flushed || w.Body.String() != "data: streamed\n\n" {
		t.Fatalf("stream response changed: %v", w)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/panic", nil))
	if w.Code != 500 || strings.Contains(console.String(), "panic-secret-value") {
		t.Fatalf("panic handling changed or leaked a credential: %v %s", w, console.Bytes())
	}

	// Wait for the HTTP handler to finish before reading its log records.
	var upgradeLogs bytes.Buffer
	upgradeProvider, err := New(Options{ConsoleWriter: &upgradeLogs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upgradeProvider.Close() })
	finished := make(chan struct{})
	upgraded := upgradeProvider.Middleware(mux, RequestOptions{RoutePattern: func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		return pattern
	}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		upgraded.ServeHTTP(w, r)
	}))
	defer server.Close()
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(conn, "GET /api/upgrade HTTP/1.1\r\nHost: local\r\nConnection: Upgrade\r\nUpgrade: example\r\n\r\n")
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade response: %v %v", response, err)
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("upgrade handler did not finish")
	}
	upgrade := records(t, upgradeLogs.Bytes())
	if len(upgrade) != 1 || upgrade[0]["res"].(map[string]any)["status"] != float64(http.StatusSwitchingProtocols) {
		t.Fatalf("upgrade status was not logged: %v", upgrade)
	}
}

func TestFromConfigOptIn(t *testing.T) {
	root := t.TempDir()
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if provider, err := FromConfig(cfg); provider != nil || err != nil {
		t.Fatalf("default logging changed: %v %v", provider, err)
	}
	const deployed = `{"logging":{"level":"warn","console":{"enabled":false}}}`
	path := filepath.Join(root, "deployed.json")
	if err := os.WriteFile(path, []byte(deployed), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(config.Options{Root: root, ConfigPath: path, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	provider, err := FromConfig(cfg)
	if err != nil || provider == nil {
		t.Fatalf("deployed logging unavailable: %v %v", provider, err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	if provider.Logger().Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("deployed threshold was ignored")
	}
	provider.Logger().Warn("configured warning")
	files, err := filepath.Glob(filepath.Join(root, "storage", "logs", "app.*.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("default configured journal path: %v %v", files, err)
	}
}
