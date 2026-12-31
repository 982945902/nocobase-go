package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/config"
)

func TestMutationAuditRecordsTargetsAndSkipsReplay(t *testing.T) {
	var events []Event
	s := captureEvents(t, Config{CaptureBody: new(true), Redact: RedactRules{Paths: []string{"Data.members.email"}}}, &events)
	target, resolve := RecordTargets("authorizationPermissionSets", true)
	mux := http.NewServeMux()
	mux.HandleFunc("PATCH /sets/{key}", DescribeAudit(RouteOptions{
		Action: "update", Resource: "settings:authorization.permission-sets", Target: target, ResolveTargets: resolve,
	}, func(w http.ResponseWriter, r *http.Request) {
		scope := ScopeFrom(r.Context())
		scope.Actor = Actor{Type: "apiKey", UserID: "user", APIKeyID: "id"}
		scope.Roles = []string{"root", "root"}
		var input map[string]any
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		if input["password"] != "sensitive" {
			t.Error("audit changed the request body")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "request-123")
		w.Header().Set("Idempotency-Replayed", r.Header.Get("Replay"))
		_, _ = w.Write([]byte(`{"data":{"key":"renamed","members":[{"email":"sensitive","state":"active"}]}}`))
	}))
	serve := s.Middleware(mux, RequestOptions{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	for _, replay := range []string{"false", "true"} {
		r := httptest.NewRequest(http.MethodPatch, "/sets/old", strings.NewReader(`{"password":"sensitive"}`))
		r.RemoteAddr = "192.0.2.1:1000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Replay", replay)
		r.Header.Set("X-Forwarded-For", "203.0.113.9, 198.51.100.7, 192.0.2.2")
		w := httptest.NewRecorder()
		serve.ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sensitive") {
			t.Fatal("audit changed the response")
		}
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want one", len(events))
	}
	event := events[0]
	if event.RequestID != "request-123" || event.Outcome != "success" || event.Actor.APIKeyID != "id" || len(event.Roles) != 1 || event.IP != "198.51.100.7" {
		t.Fatalf("incorrect request metadata: %+v", event)
	}
	if event.Source == nil || event.Source.Key != "old" || len(event.Targets) != 1 || event.Targets[0].Key != "renamed" {
		t.Fatalf("incorrect rename targets: %+v", event)
	}
	data, err := json.Marshal(event)
	if err != nil || strings.Contains(string(data), "sensitive") || !strings.Contains(string(data), `"state":"active"`) {
		t.Fatalf("incorrect snapshot: %s", data)
	}
}

func TestAuditDenialAndAuthenticationPrivacy(t *testing.T) {
	var events []Event
	s := captureEvents(t, Config{CaptureBody: new(true)}, &events)
	mux := http.NewServeMux()
	for _, route := range []struct {
		path                 string
		authAttempt, capture bool
	}{{"/denied", false, true}, {"/sign-in", true, true}, {"/ldap/test", false, false}} {
		mux.HandleFunc("POST "+route.path, DescribeAudit(RouteOptions{
			Action: "test", AuthenticationAttempt: route.authAttempt, CaptureBody: &route.capture,
			Target: func(*http.Request) Targets { return Targets{Targets: []Target{{Collection: "users", Key: "login"}}} },
		}, func(w http.ResponseWriter, r *http.Request) {
			ScopeFrom(r.Context()).Actor = Actor{Type: "user", UserID: "internal-id"}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","reason":"FORBIDDEN","domain":"auth","message":"sensitive error"}}`))
		}))
	}
	handler := s.Middleware(mux, RequestOptions{})
	for _, path := range []string{"/denied", "/sign-in", "/ldap/test"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
	}
	if len(events) != 3 {
		t.Fatalf("got %d events, want three", len(events))
	}
	denied, signIn, ldap := events[0], events[1], events[2]
	if want := json.Number("403"); denied.Outcome != "denied" || denied.Actor.UserID != "internal-id" || RecordKey(denied.Response, "error", "code") != want {
		t.Fatalf("denial metadata: %+v", denied)
	}
	if RecordKey(denied.Response, "error", "message") != nil {
		t.Fatal("denial captured error message")
	}
	if signIn.Actor.Type != "anonymous" || signIn.Outcome != "failure" || signIn.Response != nil || signIn.Targets[0].Key != nil {
		t.Fatalf("failed authentication leaked data: %+v", signIn)
	}
	if ldap.Outcome != "denied" || ldap.Request != nil || ldap.Response != nil {
		t.Fatalf("route opt-out captured body: %+v", ldap)
	}
}

func TestConfigAuditRedactsTypedNestedMetadata(t *testing.T) {
	var events []Event
	s := captureEvents(t, Config{}, &events)
	s.RecordConfigChange("update", []string{"auth.secret"}, "operator", map[string]any{
		"change": struct{ Password string }{"sensitive"},
		"url":    "https://someone:pass@example.test/hooks/token?x=sensitive",
	})
	if len(events) != 1 {
		t.Fatalf("got %d events, want one", len(events))
	}
	event := events[0]
	if event.Actor.UserID != "operator" || event.Targets[0].Key != "auth.secret" || event.OperationName != "Update configuration" {
		t.Fatalf("configuration metadata: %+v", event)
	}
	if RecordKey(event.Metadata, "change", "Password") != masked || RecordKey(event.Metadata, "url") != "https://example.test/hooks/[redacted]?[redacted]" {
		t.Fatalf("incorrect redaction: %#v", event.Metadata)
	}
}

func TestMiddlewareAuditsOnlyCommittedConfigurationChanges(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "config.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`CREATE TABLE config_meta (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO config_meta VALUES ('store', 0, '');
		CREATE TABLE config_entries (path TEXT PRIMARY KEY, value JSON, sealed_value TEXT, updated_at TEXT NOT NULL, updated_by TEXT);`)
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	service := captureEvents(t, Config{}, &events)
	paths := []string{"auth.connection"}
	handler := service.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := config.UpdateStoreEntries(r.Context(), db, paths, r.Header.Get("Revision"), "operator", func(config.StoreSnapshot) (map[string]config.StoreChange, error) {
			return map[string]config.StoreChange{"auth.connection": {SealedValue: "private-envelope"}}, nil
		})
		if err != nil {
			w.WriteHeader(http.StatusConflict)
		}
	}), RequestOptions{})
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		request := httptest.NewRequest(http.MethodPost, "/settings", nil)
		request.Header.Set("Revision", "0")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != status {
			t.Fatalf("got %d, want %d", response.Code, status)
		}
	}
	if len(events) != 1 {
		t.Fatalf("got %d config events, want one", len(events))
	}
	event := events[0]
	if event.Actor.UserID != "operator" || event.Targets[0].Key != paths[0] || RecordKey(event.Metadata, "ops", paths[0]) != "set" || RecordKey(event.Metadata, "revision", "after") != "1" {
		t.Fatalf("unexpected config event: %+v", event)
	}
	encoded, err := json.Marshal(event)
	if err != nil || strings.Contains(string(encoded), "private-envelope") {
		t.Fatalf("configuration event leaked stored values: %s", encoded)
	}
}

func TestFileReceiverRotatesAndRetainsOnlyPrivateSegments(t *testing.T) {
	storage := t.TempDir()
	directory := filepath.Join(storage, "logs")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(directory, "audit.2000-01-01.000000.jsonl")
	if err := os.WriteFile(archive, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(archive, old, old); err != nil {
		t.Fatal(err)
	}
	config := Config{Transports: map[string]Destination{"disk": {Driver: "file", Options: map[string]any{
		"path": "logs/audit.jsonl", "maxFileSizeMB": 0.00001, "retentionDays": 1,
	}}}}
	s := New(func(message, destination string) { t.Errorf("audit %s: %s", destination, message) })
	t.Cleanup(s.Close)
	if err := s.Start(config, storage); err != nil {
		t.Fatal(err)
	}
	s.Record(Event{RequestID: "first"})
	s.Record(Event{RequestID: "second"})
	files, err := os.ReadDir(directory)
	if err != nil || len(files) != 2 {
		t.Fatalf("wanted two current segments, got %v (%v)", files, err)
	}
	for i, requestID := range []string{"first", "second"} {
		file := files[i]
		data, err := os.ReadFile(filepath.Join(directory, file.Name()))
		var event Event
		if err != nil || json.Unmarshal(data, &event) != nil || event.RequestID != requestID || !strings.HasSuffix(string(data), "\n") {
			t.Fatalf("invalid JSONL record: %q (%v)", data, err)
		}
	}
}

func captureEvents(t *testing.T, cfg Config, events *[]Event) *Service {
	t.Helper()
	s := New(func(message, destination string) { t.Errorf("audit %s: %s", destination, message) })
	t.Cleanup(s.Close)
	if err := s.RegisterDriver(Driver{Name: "memory", CreateTransport: func(map[string]any, TransportContext) (Receiver, error) {
		return ReceiverFunc(func(_ context.Context, event Event) error {
			*events = append(*events, event)
			return nil
		}), nil
	}}); err != nil {
		t.Fatal(err)
	}
	cfg.Transports = map[string]Destination{"test": {Driver: "memory"}}
	if err := s.Start(cfg, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return s
}
