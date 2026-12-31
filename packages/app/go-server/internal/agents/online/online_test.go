package online

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/testpg"
)

func onlineHost(t *testing.T) *host.Host {
	t.Helper()
	root := t.TempDir()
	dbm, err := database.NewManager(config.Database{Dialect: "sqlite", Filename: filepath.Join(root, "online.sqlite")}, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dbm.Close() })
	db, err := dbm.Open(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return onlineFixture(t, root, db)
}

func onlineFixture(t *testing.T, root string, db *sql.DB) *host.Host {
	t.Helper()
	h := &host.Host{DB: db, Authz: authorization.New(db), Config: config.Config{Paths: config.Paths{Storage: root}}}
	at := "2026-01-02T03:04:05.000Z"
	write(t, h, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES ('online-user','Online User','online@example.test',?,?)`, at, at)
	write(t, h, `INSERT INTO authorization_permission_sets (id,key,title,grants,created_at,updated_at) VALUES ('online-root','root','Root','[]',?,?) ON CONFLICT(key) DO NOTHING`, at, at)
	write(t, h, `INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('online-role','user','online-user','root',?,?)`, at, at)
	return h
}

func write(t *testing.T, h *host.Host, query string, args ...any) {
	t.Helper()
	if _, err := h.DB.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func requestToken(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/work", nil)
	r.Header.Set(TokenHeader, token)
	return r
}

func requireStatus(t *testing.T, err error, status int) {
	t.Helper()
	got := apierror.Recognize(err)
	if got == nil || got.HTTPStatus() != status {
		t.Fatalf("wanted HTTP %d, got %v", status, err)
	}
}

func TestPostgresOnlineExecution(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(*testing.T, *host.Host)
	}{
		{"permissions", exerciseCredentialEffectivePermissions},
		{"sandbox", exerciseToolSandboxAndLocalDispatch},
		{"shutdown", exerciseShutdownDrainsActiveTool},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.run(t, onlineFixture(t, t.TempDir(), testpg.Open(t)))
		})
	}
}

func TestOnlineCredentialEffectivePermissions(t *testing.T) {
	exerciseCredentialEffectivePermissions(t, onlineHost(t))
}

func exerciseCredentialEffectivePermissions(t *testing.T, h *host.Host) {
	read := authorization.ActionAccess("test/work", "read")
	writeAction := authorization.ActionAccess("test/work", "write")
	human := authorization.ActionAccess("test/human", "read")
	settings := authorization.ActionAccess("test/settings", "read")
	for check, opts := range map[authorization.Check]authorization.ActionOptions{
		read: {CredentialAllowed: true}, writeAction: {CredentialAllowed: true, HighRisk: true},
		human: {CredentialAllowed: true, HumanOnly: true}, settings: {CredentialAllowed: true, Surface: "settings"},
		authorization.ActionAccess("agents.services", "read"): {CredentialAllowed: true},
		authorization.ActionAccess("shipping", "publish"):     {CredentialAllowed: true, CatalogRisk: "high"},
	} {
		if err := h.Authz.Register(check, opts); err != nil {
			t.Fatal(err)
		}
	}
	at := "2026-01-02T03:04:05.000Z"
	write(t, h, `INSERT INTO ag_agents (id,name,owner_user_id,type,source,status,action_scope,actions,created_at,updated_at) VALUES ('agent','Agent','online-user','online','service','enabled','explicit','["test/work/write","test/human/read","test/settings/read"]',?,?)`, at, at)
	clock := time.Now()
	s := New(h, Options{TokenTTL: time.Minute})
	s.now = func() time.Time { return clock }
	ctx := t.Context()
	exec, err := s.Begin(ctx, Start{UserID: "online-user", ExecutionID: "turn", ConversationID: "conversation", AgentID: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if len(s.leases) != 0 {
		t.Fatal("starting a turn issued a credential")
	}
	token, err := exec.credential()
	if err != nil {
		t.Fatal(err)
	}
	if !IsToken(token) || len(s.leases) != 1 || s.leases[sha256.Sum256([]byte(token))].execution != exec {
		t.Fatal("credential lease was not scoped to the execution")
	}
	r := requestToken(token)
	if identity, err := s.Admit(r, RoutePolicy{Accept: true, Action: "test/work/write", RequiresAny: []string{"missing/x", "test/settings/read"}}); err != nil || identity.UserID != "online-user" || identity.ExecutionID != "turn" || identity.ConversationID != "conversation" || !identity.Permissions.IsCredential() {
		t.Fatalf("unexpected identity: %+v, %v", identity, err)
	}
	for _, policy := range []RoutePolicy{{}, {Accept: true, Action: "test/human/read"}, {Accept: true, Action: "test/work/read"}, {Accept: true, RequiresAll: []string{"test/work/write", "test/human/read"}}} {
		_, err := s.Admit(r, policy)
		requireStatus(t, err, http.StatusForbidden)
	}
	_, err = New(h, Options{}).Admit(r, RoutePolicy{Accept: true})
	requireStatus(t, err, http.StatusUnauthorized)
	if identity, err := s.Admit(requestToken("fgr_elsewhere"), RoutePolicy{Accept: true}); identity != nil || err != nil {
		t.Fatal("run token recognized as online")
	}
	write(t, h, `UPDATE ag_agents SET action_scope='caller_business' WHERE id='agent'`)
	for _, key := range []string{"test/work/write", "test/settings/read", "test/human/read", "agents.services/read", "shipping/publish"} {
		_, err := s.Admit(r, RoutePolicy{Accept: true, Action: key})
		requireStatus(t, err, http.StatusForbidden)
	}
	if _, err := s.Admit(r, RoutePolicy{Accept: true, Action: "test/work/read"}); err != nil {
		t.Fatal(err)
	}
	write(t, h, `UPDATE ag_agents SET status='disabled' WHERE id='agent'`)
	_, err = s.Admit(r, RoutePolicy{Accept: true})
	requireStatus(t, err, http.StatusUnauthorized)
	write(t, h, `UPDATE ag_agents SET status='enabled' WHERE id='agent'`)
	write(t, h, `DELETE FROM authorization_permission_set_assignments WHERE id='online-role'`)
	_, err = s.Admit(r, RoutePolicy{Accept: true, Action: "test/work/read"})
	requireStatus(t, err, http.StatusForbidden)
	clock = clock.Add(time.Minute)
	_, err = s.Admit(r, RoutePolicy{Accept: true})
	requireStatus(t, err, http.StatusUnauthorized)
}

func TestOnlineToolSandboxAndLocalDispatch(t *testing.T) {
	exerciseToolSandboxAndLocalDispatch(t, onlineHost(t))
}

func exerciseToolSandboxAndLocalDispatch(t *testing.T, h *host.Host) {
	at := "2026-01-02T03:04:05.000Z"
	write(t, h, `INSERT INTO ag_skills (id,slug,name,description,created_at,updated_at) VALUES ('skill','sample','Sample','Sample instructions',?,?)`, at, at)
	write(t, h, `INSERT INTO ag_skill_versions (id,skill_id,version,name,description,content,content_hash,created_at) VALUES ('version','skill',1,'Sample','Sample instructions','A read-only skill.','sample-hash',?)`, at)
	write(t, h, `INSERT INTO ag_skill_attachments (id,skill_id,scope,scope_id,created_at) VALUES ('attached','skill','global','default',?)`, at)
	mux := http.NewServeMux()
	s := New(h, Options{Handler: mux})
	var seenToken string
	mux.HandleFunc("GET /api/agents/conversations", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		identity, err := s.Admit(r, RoutePolicy{Accept: true, Action: AgentsView})
		if err != nil {
			return err
		}
		seenToken = r.Header.Get(TokenHeader)
		if identity == nil || identity.UserID != "online-user" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			return errors.New("unexpected command identity")
		}
		return json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": identity.UserID, "title": seenToken}}})
	}))
	ctx := t.Context()
	exec, err := s.Begin(ctx, Start{UserID: "online-user", ExecutionID: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	shell := func(execution *Execution, command string) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"command": command})
		value, err := execution.Call(ctx, execution.BashTool(), string(raw))
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)
	}
	if value, err := exec.Instructions(ctx); err != nil || !strings.Contains(value, "sample") || len(s.leases) != 0 {
		t.Fatalf("instructions/credential: %q, %v", value, err)
	}
	value, err := exec.Call(ctx, exec.SkillTool(), `{"name":"sample"}`)
	if err != nil || !strings.Contains(value.(map[string]any)["output"].(string), "A read-only skill.") {
		t.Fatalf("skill: %v, %v", value, err)
	}
	if result := shell(exec, "mkdir -p work; printf 'alpha\nbeta\n' > work/file; grep beta work/file"); result["ok"] != true || !strings.Contains(result["output"].(string), "beta") {
		t.Fatal(result)
	}
	if result := shell(exec, "cat work/file; cat /skills/sample/SKILL.md"); result["ok"] != true || !strings.Contains(result["output"].(string), "A read-only skill.") {
		t.Fatal(result)
	}
	for _, command := range []string{"cat /etc/passwd", "echo escape > /tmp/../skills/sample/SKILL.md", "/bin/sh -c 'exit 0'", "curl https://example.invalid", "eval 'echo leaked'", "cat <(printf secret)", "find / -exec cat {} \\;"} {
		if result := shell(exec, command); result["ok"] != false {
			t.Fatalf("unexpectedly ran %q: %v", command, result)
		}
	}
	if result := shell(exec, "nb conversation list"); result["ok"] != true || !strings.Contains(result["output"].(string), "TITLE") || !strings.Contains(result["output"].(string), "online-user") || strings.Contains(result["output"].(string), tokenPrefix) || !IsToken(seenToken) {
		t.Fatal(result)
	}
	t.Setenv("ONLINE_SANDBOX_PRIVATE", "host-marker")
	if result := shell(exec, "for i in $(seq 1 3); do nb conversation list --json > /tmp/list || exit 1; done; env; find /tmp /skills -type f; cat /tmp/list"); result["ok"] != true || !strings.Contains(result["output"].(string), "online-user") || strings.Contains(result["output"].(string), "host-marker") || strings.Contains(result["output"].(string), tokenPrefix) {
		t.Fatal(result)
	}
	credential, err := exec.credential()
	if err != nil || credential != seenToken {
		t.Fatal("execution did not reuse its credential")
	}
	other, err := s.Begin(ctx, Start{UserID: "online-user", ExecutionID: "separate", SkillIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if result := shell(other, "cat work/file"); result["ok"] != false {
		t.Fatal("scratch shared across executions")
	}
	exec.Close()
	_, err = s.Admit(requestToken(seenToken), RoutePolicy{Accept: true})
	requireStatus(t, err, http.StatusUnauthorized)
}

func TestOnlineShutdownDrainsActiveTool(t *testing.T) {
	exerciseShutdownDrainsActiveTool(t, onlineHost(t))
}

func exerciseShutdownDrainsActiveTool(t *testing.T, h *host.Host) {
	s := New(h, Options{})
	exec, err := s.Begin(t.Context(), Start{UserID: "online-user", ExecutionID: "turn", HoldUntilClose: true, SkillIDs: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	token, err := exec.credential()
	if err != nil {
		t.Fatal(err)
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		defer exec.Close()
		_, _ = exec.Call(t.Context(), Tool{Name: "wait", Execute: func(ctx context.Context, _ map[string]any) (any, error) {
			close(entered)
			<-ctx.Done()
			<-release
			return nil, nil
		}}, `{}`)
	}()
	<-entered
	shutdown := make(chan error, 1)
	go func() { shutdown <- s.Shutdown(t.Context()) }()
	<-exec.Context().Done()
	select {
	case err := <-shutdown:
		t.Fatalf("shutdown released in-flight work: %v", err)
	default:
	}
	if _, err := s.Admit(requestToken(token), RoutePolicy{Accept: true}); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-finished
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	_, err = s.Admit(requestToken(token), RoutePolicy{Accept: true})
	requireStatus(t, err, http.StatusUnauthorized)
}
