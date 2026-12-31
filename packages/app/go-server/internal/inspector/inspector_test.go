package inspector_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/stockdb"
)

func TestInspectorSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "inspector.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exerciseInspector(t, db)
}

func TestInspectorPostgres(t *testing.T) {
	host, template := os.Getenv("NB_DATABASE_TEST_PG_HOST"), os.Getenv("NB_DATABASE_TEST_PG_TEMPLATE")
	if host == "" || template == "" {
		t.Skip("requires a PostgreSQL cluster and reference database")
	}
	conf := config.Database{Dialect: "postgres", Database: "postgres", Host: host, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME")}
	open := func(conf config.Database) *sql.DB {
		t.Helper()
		manager, err := database.NewManager(conf, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		db, err := manager.Open(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	admin := open(conf)
	name := "nb_inspector_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	template = `"` + strings.ReplaceAll(template, `"`, `""`) + `"`
	if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE `+name+` TEMPLATE `+template); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	conf.Database = name
	exerciseInspector(t, open(conf))
}

func exerciseInspector(t *testing.T, db *sql.DB) {
	t.Helper()
	db.SetMaxOpenConns(1)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"inspector-admin", "alice", "bob"} {
		exec(`INSERT INTO "user"(id,name,email,created_at,updated_at) VALUES(?,?,?,'2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z')`, id, id, id+"@example.test")
	}
	exec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('inspect-root-set','root','[]','2026-01-01','2026-01-01') ON CONFLICT (key) DO NOTHING`)
	exec(`INSERT INTO authorization_permission_sets (id,key,title,grants,created_at,updated_at) VALUES ('inspect-set','inspect','"Inspector group"',?,'2026-01-01','2026-01-01')`, `[
		{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":{"type":"records","ids":["alice","missing"]}}}},{"action":"retired"}]},
		{"resource":{"type":"resource","id":"inspect-directory"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"directory":{"type":"all"}}}},{"action":"view","policy":{"type":"composite","scopes":{"retired":true}}}]},
		{"resource":{"type":"database.collection","id":"user"},"actions":[{"action":"update","policy":{"type":"database","fields":["missing"]}}]}
	]`)
	exec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('inspect-public','inspect-public',?,'2026-01-01','2026-01-01')`, `[{"resource":{"type":"page","id":"inspect-public"},"actions":[{"action":"access"}]}]`)
	for _, a := range [][4]string{{"inspect-root", "user", "inspector-admin", "root"}, {"inspect-department", "department", "sales", "inspect"}, {"inspect-default", "authenticated", "*", "inspect-public"}} {
		exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES (?,?,?,?,'2026-01-01','2026-01-01')`, a[0], a[1], a[2], a[3])
	}
	acl := authorization.New(db)
	if err := acl.Register(authorization.ActionAccess("inspect-directory", "view"), authorization.ActionOptions{Collection: "user", ScopeKey: "directory", Operation: "read"}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO authorization_restriction_rules (id,key,resource_type,resource_id,actions,created_at,updated_at) VALUES ('inspect-restriction','inspect-restriction','resource','inspect-directory',?,'2026-01-01','2026-01-01')`, `[{"action":"view","scopeKey":"directory","selection":{"type":"records","ids":["alice"]}}]`)
	exec(`INSERT INTO authorization_restriction_rule_assignments (id,restriction_rule_id,subject_type,subject_id,created_at) VALUES ('inspect-restrict-sales','inspect-restriction','department','sales','2026-01-01')`)
	if err := acl.RegisterSubjectSource("department", func(_ context.Context, p authorization.Principal) ([]string, error) {
		if p.ID == "alice" {
			return []string{"sales"}, nil
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ id, section string }{{"unplaced", ""}, {"placed", "business"}} {
		check := authorization.Check{Resource: authorization.Resource{Type: "reports", ID: item.id}, Action: "view"}
		if err := acl.Register(check, authorization.ActionOptions{Section: item.section}); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	principal := func(r *http.Request) (authorization.Principal, error) {
		id := r.Header.Get("X-Inspector-Test-Actor")
		if id == "" {
			return authorization.Principal{}, apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "AUTHENTICATION_REQUIRED", Domain: "authentication", Message: "Sign in."})
		}
		return authorization.Principal{Type: "user", ID: id}, nil
	}
	if err := inspector.Register(mux, db, principal, nil, acl, config.Config{}); err != nil {
		t.Fatal(err)
	}
	if err := apikeys.New(db, acl).Register(mux, principal); err != nil {
		t.Fatal(err)
	}
	request := func(method, path, actor, key, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Inspector-Test-Actor", actor)
		if key != "" {
			r.Header.Set(apikeys.Header, key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s with %s = %d, want %d: %s", method, path, body, w.Code, status, w.Body)
		}
		return w.Body.String()
	}
	const base = "/api/authorization/inspector"
	call := func(method, path, body string, status int, expected ...string) string {
		t.Helper()
		response := request(method, base+path, "inspector-admin", "", body, status)
		for _, value := range expected {
			if !strings.Contains(response, value) {
				t.Fatalf("%s %s did not contain %s: %s", method, path, value, response)
			}
		}
		return response
	}
	request("GET", base+"/health", "", "", "", 401)
	request("POST", base+"/decide", "alice", "", "invalid JSON", 403)
	const user = `"subject":{"type":"user","id":"alice"}`
	const department = `"subject":{"type":"department","id":"sales"}`
	const view = `"resource":{"type":"resource","id":"users"},"action":"view"`
	const page = `"resource":{"type":"page","id":"inspect-public"},"action":"access"`
	call("POST", "/decide", `{`+user+`,`+view+`}`, 200, `"effect":"conditional"`, `"checks":[{`, `"id":"user"`)
	call("POST", "/decide", `{`+department+`,`+page+`}`, 200, `"effect":"deny"`)
	call("POST", "/decide", `{`+user+`,`+page+`}`, 200, `"effect":"permit"`)
	batch := call("POST", "/batchDecide", `{`+user+`,"checks":[{`+page+`},{`+view+`},{"resource":{"type":"resource","id":"users"},"action":"retired"}]}`, 200)
	var decisions struct {
		Data []struct{ Decision struct{ Effect string } }
	}
	if err := json.Unmarshal([]byte(batch), &decisions); err != nil || len(decisions.Data) != 3 {
		t.Fatalf("invalid batch: %s (%v)", batch, err)
	}
	for i, expected := range []string{"permit", "conditional", "deny"} {
		if decisions.Data[i].Decision.Effect != expected {
			t.Fatalf("unexpected batch: %s", batch)
		}
	}
	for _, body := range []string{`{` + user + `,"checks":null}`, `{` + user + `,"checks":[]}`, `{` + user + `,"checks":[null]}`, `{` + user + `,"checks":[{` + view + `,"unused":true}]}`} {
		call("POST", "/batchDecide", body, 400)
	}
	call("POST", "/records", `{`+user+`,`+view+`,"scope":"user","ids":["alice","bob","missing","alice"]}`, 200, `"reached":["alice"]`)
	call("POST", "/records", `{`+user+`,`+view+`,"scope":"wrong","ids":["alice"]}`, 200, `"reached":[]`)
	const namedScope = `"resource":{"type":"resource","id":"inspect-directory"},"action":"view"`
	call("POST", "/decide", `{`+user+`,`+namedScope+`}`, 200, `"policies":{"directory":`, `"type":"database"`, `"operator":"$in"`, `"code":"SELECTION_RESTRICTED"`)
	call("POST", "/records", `{`+user+`,`+namedScope+`,"scope":"directory","ids":["alice","bob"]}`, 200, `"reached":["alice"]`)
	call("POST", "/records", `{`+user+`,`+namedScope+`,"scope":"user","ids":["alice"]}`, 200, `"reached":[]`)
	call("GET", "/configuredAccess?subjectType=user&subjectId=alice", "", 200, `"title":"Inspector group"`, `"sources":[{"type":"department","id":"sales"}]`, `"types":["resource","database.collection","page"]`)
	call("GET", "/configuredAccess?subjectType=department&subjectId=sales", "", 200, `"subjects":[]`)
	call("GET", "/options", "", 200, `"subjectTypes":[`, `"id":"placed"`)
	call("GET", "/subjects/user?q=ALI&pageSize=1", "", 200, `"id":"alice"`, `"total":1`)
	call("GET", "/subjects/unknown", "", 404, `"reason":"UNKNOWN_SUBJECT_TYPE"`)
	call("POST", "/subjects/user/resolve", `{"ids":["bob","missing"]}`, 200, `"data":[{"id":"bob"`)
	call("GET", "/health", "", 200, `"action":"retired","code":"UNKNOWN_ACTION"`, `"code":"INVALID_WRITE_GRANT"`, `"code":"UNKNOWN_DATA_SCOPE","scope":"view.retired"`, `"unplaced":[{"type":"reports","id":"unplaced"}]`)

	body := `{"name":"Inspector key","expiresInDays":10,"permissions":{"grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":{"type":"records","ids":["alice"]}}}}]}]}}`
	issueKey := func(path string) (string, string) {
		t.Helper()
		issuance := request("POST", path, "inspector-admin", "", body, 201)
		var issued struct {
			Data struct {
				Secret string
				Key    struct{ ID string }
			}
		}
		if err := json.Unmarshal([]byte(issuance), &issued); err != nil || issued.Data.Secret == "" || issued.Data.Key.ID == "" {
			t.Fatalf("failed to decode issued credential: %v", err)
		}
		return issued.Data.Key.ID, issued.Data.Secret
	}
	id, secret := issueKey("/api/apiKeys")
	key := fmt.Sprintf(`"subject":{"type":"apiKey","id":%q}`, id)
	call("GET", "/configuredAccess?subjectType=apiKey&subjectId="+id, "", 200, `"state":"active"`, `"holder":{"type":"user","id":"inspector-admin"}`)
	call("POST", "/records", `{`+key+`,`+view+`,"scope":"user","ids":["alice","bob"]}`, 200, `"reached":["alice"]`)
	call("POST", "/decide", `{`+key+`,`+page+`}`, 200, `"code":"KEY_HUMAN_ONLY"`, `"keyId":"`+id+`"`, `"reason":"Page access requires a person"`)
	var lastRequest sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT last_request FROM apikey WHERE id=?`, id).Scan(&lastRequest); err != nil || lastRequest.Valid {
		t.Fatalf("inspection changed credential usage: %v", err)
	}
	request("GET", base+"/health", "inspector-admin", secret, "", 403)
	exec(`UPDATE apikey SET expires_at='2000-01-01T00:00:00.000Z' WHERE id=?`, id)
	call("POST", "/decide", `{`+key+`,`+view+`}`, 200, `"code":"KEY_EXPIRED"`)
	exec(`UPDATE apikey SET enabled=FALSE WHERE id=?`, id)
	call("POST", "/decide", `{`+key+`,`+view+`}`, 200, `"code":"KEY_DISABLED"`)
	call("POST", "/decide", `{"subject":{"type":"apiKey","id":"unknown"},`+view+`}`, 404, `"reason":"INSPECTOR_SUBJECT_NOT_FOUND"`)
	systemID, systemSecret := issueKey("/api/systemApiKeys")
	system := fmt.Sprintf(`"subject":{"type":"apiKey","id":%q}`, systemID)
	call("GET", "/configuredAccess?subjectType=apiKey&subjectId="+systemID, "", 200, `"hidden":true`, `"personless":true`)
	call("POST", "/records", `{`+system+`,`+view+`,"scope":"user","ids":["alice","bob"]}`, 200, `"reached":["alice"]`)
	request("GET", base+"/health", "inspector-admin", systemSecret, "", 403)
}
