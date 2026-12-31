package variables

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/secrets"
	"nocobase.local/server/internal/stockdb"
)

func variablesDB(t *testing.T, pg bool) *sql.DB {
	t.Helper()
	cfg := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "variables.sqlite")}
	if pg {
		host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if host == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		cfg = config.Database{Dialect: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin, err := database.NewManager(cfg, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.Close() })
		conn, err := admin.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Database = "variables_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := conn.ExecContext(t.Context(), "CREATE DATABASE "+cfg.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := conn.ExecContext(context.Background(), "DROP DATABASE "+cfg.Database); err != nil {
				t.Error(err)
			}
		})
	}
	m, err := database.NewManager(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	db, err := m.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !pg {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestVariableRoutesAndCredentialDelivery(t *testing.T) {
	for _, dialect := range []string{"SQLite", "Postgres"} {
		t.Run(dialect, func(t *testing.T) { exerciseVariables(t, variablesDB(t, dialect == "Postgres")) })
	}
}

func exerciseVariables(t *testing.T, db *sql.DB) {
	ctx := t.Context()
	var now any = "2026-01-01T00:00:00.000Z"
	if database.IsPostgres(db) {
		now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	write := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	write(`INSERT INTO "user" (id, name, email, created_at, updated_at) VALUES ('variable-admin', 'Variable Admin', 'variable-admin@example.invalid', ?, ?)`, now, now)
	write(`INSERT INTO authorization_permission_sets (id, key, title, grants, created_at, updated_at) VALUES ('variable-root','root','Root','[]',?,?) ON CONFLICT (key) DO NOTHING`, now, now)
	write(`INSERT INTO authorization_permission_set_assignments (id, subject_type, subject_id, permission_set_key, created_at, updated_at) VALUES ('variable-root-assignment', 'user', 'variable-admin', 'root', ?, ?)`, now, now)
	write(`INSERT INTO ag_agents (id, name, owner_user_id, created_at, updated_at, source, status) VALUES ('variable-agent', 'Agent', 'variable-admin', ?, ?, 'user', 'enabled')`, now, now)
	az := authorization.New(db)
	for _, action := range []string{"read", "manage"} {
		check := authorization.ActionAccess("agents.agents", action)
		if _, exists := az.RegisteredActions()[check]; !exists {
			if err := az.Register(check, authorization.ActionOptions{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	keys := []config.SecretKey{{Version: 1, Key: strings.Repeat("ab", 32)}}
	actor := authorization.Principal{Type: authorization.UserPrincipal, ID: "variable-admin"}
	h := &host.Host{DB: db, Authz: az, Config: config.Config{SecretKeys: keys},
		Principal:   func(*http.Request) (authorization.Principal, error) { return actor, nil },
		Permissions: func(r *http.Request) (*authorization.Permissions, error) { return az.Resolve(r.Context(), actor) },
		ScopeAccess: func(_ context.Context, scope, id, user string) (bool, bool, error) {
			visible := scope == "workdir" && user == actor.ID && (id == "owned" || id == "read-only")
			return visible, visible && id == "owned", nil
		},
	}
	mux := http.NewServeMux()
	if err := Register(mux, h); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got status %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	const admin = "/api/settings/agents/variables/agent/variable-agent"
	const own = "/api/me/agents/variables/workdir/owned"
	request("GET", "/api/me/agents/variables/agent/variable-agent", "", 404)
	request("GET", "/api/me/agents/variables/workdir/missing", "", 404)
	request("GET", "/api/me/agents/variables/workdir/read-only", "", 200)
	request("PUT", "/api/me/agents/variables/workdir/read-only/FLAG", `{"value":""}`, 403)
	request("PUT", admin+"/PATH", `{"value":""}`, 400)
	withoutType := httptest.NewRecorder()
	mux.ServeHTTP(withoutType, httptest.NewRequest("PUT", admin+"/FLAG", strings.NewReader(`{"value":"ignored"}`)))
	if withoutType.Code != 400 || !strings.Contains(withoutType.Body.String(), "valueRequired") {
		t.Fatal("an untyped body supplied a new variable value")
	}
	request("PUT", admin+"/FLAG", `{"value":"synthetic-value","teamRunnersOnly":true}`, 200)
	var stored string
	if err := db.QueryRowContext(ctx, `SELECT value_encrypted FROM ag_secrets WHERE scope_id = 'variable-agent' AND name = 'FLAG'`).Scan(&stored); err != nil || !strings.HasPrefix(stored, "nbs1.1.") || strings.Contains(stored, "synthetic-value") {
		t.Fatalf("value not sealed at rest, error %v", err)
	}
	request("PUT", admin+"/FLAG", `{"teamRunnersOnly":false}`, 200)
	if w := request("GET", admin, "", 200); strings.Contains(w.Body.String(), "synthetic-value") || !strings.Contains(w.Body.String(), `"teamRunnersOnly":false`) {
		t.Fatal("variable listing exposed its value or lost its restriction flag")
	}
	if w := request("POST", admin+"/reveal", "", 200); !strings.Contains(w.Body.String(), "synthetic-value") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("reveal response omitted the stored synthetic value or cache control")
	}
	request("PUT", own+"/FLAG", `{"fromRunner":true}`, 200)
	request("PUT", own+"/FLAG", `{"teamRunnersOnly":false}`, 400)
	request("PUT", own+"/SECOND", `{"value":"","teamRunnersOnly":true}`, 200)
	request("POST", own+"/reveal", "", 200)

	store := NewService(db, keys)
	unconfigured := NewService(db, nil)
	if _, err := unconfigured.ForJob(ctx, db, []Ref{{"workdir", "owned", "SECOND"}}, "test-job", "unknown-runner"); !errors.Is(err, ErrJobSecretsNotAllowed) {
		t.Fatalf("runner trust must be checked before secret decryption, got %v", err)
	}
	h.Config.SecretKeys = nil
	withoutSecrets := http.NewServeMux()
	if err := Register(withoutSecrets, h); err != nil {
		t.Fatal(err)
	}
	missingKey := httptest.NewRecorder()
	withoutSecrets.ServeHTTP(missingKey, httptest.NewRequest("POST", own+"/reveal", nil))
	if missingKey.Code != 503 || !strings.Contains(missingKey.Body.String(), "SECRETS_KEY_MISSING") {
		t.Fatalf("missing key: expected 503, got %d", missingKey.Code)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	prepared, err := store.PrepareRun(ctx, tx, []Target{{"agent", "variable-agent"}, {"workdir", "owned"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(prepared.Passthrough, []string{"FLAG"}) || !reflect.DeepEqual(prepared.TeamOnly, []Ref{{"workdir", "owned", "SECOND"}}) {
		t.Fatal("run admission metadata ignored scope precedence")
	}
	values, err := prepared.Deliver(ctx, "test-run", "test-runner")
	if err != nil || !reflect.DeepEqual(values, []Value{{"SECOND", ""}}) {
		t.Fatalf("unexpected run values, error %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var first struct {
		Data []auditEntry
		Meta map[string]string
	}
	w := request("GET", own+"/audits?pageSize=1", "", 200)
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil || len(first.Data) != 1 || first.Data[0].Action != "deliver" || first.Meta["nextPageToken"] == "" {
		t.Fatalf("delivery audit or continuation token missing: %v", err)
	}
	w = request("GET", own+"/audits?pageSize=1&pageToken="+first.Meta["nextPageToken"], "", 200)
	if !strings.Contains(w.Body.String(), `"action":"reveal"`) {
		t.Fatal("continuation skipped the reveal audit")
	}
	request("DELETE", own+"/FLAG", "", 204)
	request("DELETE", own+"/FLAG", "", 404)
	request("DELETE", admin+"/FLAG", "", 204)

	box, err := secrets.New(keys, modelKeyPurpose)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := box.Seal("synthetic-model-value", "variables-test-model")
	if err != nil {
		t.Fatal(err)
	}
	write(`INSERT INTO ag_model_services (name, title, provider, api_key_encrypted, created_at, updated_at) VALUES ('variables-test-model','Model','openai',?,?,?)`, sealed, now, now)
	if value, err := store.ModelKey(ctx, db, "variables-test-model"); err != nil || value != "synthetic-model-value" {
		t.Fatalf("opening synthetic model credential: %v", err)
	}
}
