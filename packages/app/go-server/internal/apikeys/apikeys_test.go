package apikeys

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func TestKeyLifecycleAndRecordCeiling(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "keys.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := stockdb.Install(ctx, db); err != nil {
		t.Fatal(err)
	}
	exerciseKeyLifecycle(t, db)
}

func TestPostgresKeyLifecycleAndRecordCeiling(t *testing.T) {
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
	suffix, err := randomHex(8)
	if err != nil {
		t.Fatal(err)
	}
	name := "nb_apikeys_" + suffix
	if _, err := admin.ExecContext(t.Context(), `CREATE DATABASE `+ident(name)+` TEMPLATE `+ident(template)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE `+ident(name)); err != nil {
			t.Error(err)
		}
	})
	conf.Database = name
	exerciseKeyLifecycle(t, open(conf))
}

func TestOracleKeyLifecycleAndRecordCeiling(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_APIKEYS_TEST_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_APIKEYS_TEST_ROOT to a disposable, initialized Oracle app root")
	}
	cfg, err := config.Load(config.Options{Root: root, BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, cfg.Paths.Storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil || !database.IsOracle(db) {
		t.Fatalf("open Oracle fixture: %v", err)
	}
	exerciseKeyLifecycle(t, db)
}

func exerciseKeyLifecycle(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	db.SetMaxOpenConns(1)
	mustSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var created any = "2026-01-01T00:00:00.000Z"
	if database.IsOracle(db) {
		created = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	for _, id := range []string{"root-user", "alice", "bob"} {
		mustSQL(`INSERT INTO "user"("id","name","email","created_at","updated_at") VALUES(?,?,?,?,?)`, id, id, id+"@example.test", created, created)
		t.Cleanup(func() { mustSQL(`DELETE FROM "user" WHERE "id"=?`, id) })
	}
	var roots int
	if err := db.QueryRow(`SELECT COUNT(*) FROM "authorization_permission_sets" WHERE "key"='root'`).Scan(&roots); err != nil {
		t.Fatal(err)
	}
	if roots == 0 {
		mustSQL(`INSERT INTO "authorization_permission_sets"("id","key","grants","created_at","updated_at") VALUES('test-root','root','[]',?,?)`, created, created)
		t.Cleanup(func() { mustSQL(`DELETE FROM "authorization_permission_sets" WHERE "id"='test-root'`) })
	}
	mustSQL(`INSERT INTO "authorization_permission_set_assignments"("id","subject_type","subject_id","permission_set_key","created_at","updated_at") VALUES('root-assignment','user','root-user','root',?,?)`, created, created)
	t.Cleanup(func() { mustSQL(`DELETE FROM "authorization_permission_set_assignments" WHERE "id"='root-assignment'`) })
	acl := authorization.New(db)
	cfg := config.Config{Auth: config.Auth{Authenticators: map[string]map[string]any{
		"api-key": {"type": "api-key", "enabled": true},
	}}}
	service := New(db, acl, cfg)
	mux := http.NewServeMux()
	if err := service.Register(mux, func(*http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: "root-user"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	invoke := func(method, path, body, key string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set(Header, key)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.Code, status, res.Body)
		}
		return res.Body.Bytes()
	}
	type keyResult struct {
		Data struct {
			Key struct {
				ID         string `json:"id"`
				IdentityID string `json:"identityId"`
			} `json:"key"`
			Secret string `json:"secret"`
		} `json:"data"`
	}
	issueKey := func(path string) keyResult {
		t.Helper()
		body := `{"name":"example","expiresInDays":10,"permissions":{"grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":{"type":"records","ids":["alice"]}}}}]}]}}`
		var issued keyResult
		if err := json.Unmarshal(invoke("POST", path, body, "", 201), &issued); err != nil || issued.Data.Secret == "" || issued.Data.Key.ID == "" {
			t.Fatalf("read issued credential: %v", err)
		}
		id, identity := issued.Data.Key.ID, issued.Data.Key.IdentityID
		t.Cleanup(func() {
			if identity != "" {
				mustSQL(`DELETE FROM "api_key_events" WHERE "identity_id"=?`, identity)
				mustSQL(`DELETE FROM "api_key_system_keys" WHERE "identity_id"=?`, identity)
				mustSQL(`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_id"=?`, identity)
				mustSQL(`DELETE FROM "authorization_permission_sets" WHERE "key"=?`, systemSetPrefix+identity)
			}
			mustSQL(`DELETE FROM "apikey" WHERE "id"=?`, id)
			if identity != "" {
				mustSQL(`DELETE FROM "user" WHERE "id"=?`, identity)
			}
		})
		return issued
	}
	check := authorization.ActionAccess("users", "view")
	const toggle = "auth.authenticators.api-key.enabled"
	setAuthenticator := func(value json.RawMessage) {
		t.Helper()
		snapshot, err := config.LoadStore(ctx, db, []string{toggle})
		if err != nil {
			t.Fatal(err)
		}
		_, err = config.UpdateStore(ctx, db, []string{toggle}, snapshot.Revision, "root-user", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
			return map[string]json.RawMessage{toggle: value}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	credentialRequest := func(key string) *http.Request {
		req := httptest.NewRequest("GET", "/api/swagger", nil)
		req.Header.Set(Header, key)
		return req
	}
	invoke("GET", "/api/apiKeys/none/catalog", "", "", 404)
	for _, route := range []string{"/api/apiKeys", "/api/systemApiKeys"} {
		issued := issueKey(route)
		keyID, secret := issued.Data.Key.ID, issued.Data.Secret
		invoke("GET", route, "", "", 200)
		if route == "/api/apiKeys" {
			invoke("GET", route+"/"+keyID+"/catalog", "", "", 200)
		}
		inspected, err := service.InspectKey(ctx, keyID)
		if err != nil || inspected == nil || inspected.State != "active" || inspected.Personless != (route == "/api/systemApiKeys") {
			t.Fatalf("inspect issued key: %+v, %v", inspected, err)
		}
		req := credentialRequest(secret)
		if allowed, err := service.CanReadDocs(req); err != nil || !allowed {
			t.Fatalf("documentation access = %v, %v", allowed, err)
		}
		setAuthenticator(json.RawMessage("false"))
		if allowed, err := service.CanReadDocs(req); err != nil || allowed {
			t.Fatalf("disabled authenticator documentation access = %v, %v", allowed, err)
		}
		if credential, err := service.Resolve(req); credential != nil || err == nil {
			t.Fatalf("disabled authenticator resolved a key: %v, %v", credential != nil, err)
		}
		setAuthenticator(nil)
		var last sql.NullString
		if err := db.QueryRow(`SELECT "last_request" FROM "apikey" WHERE "id"=?`, keyID).Scan(&last); err != nil || last.Valid {
			t.Fatalf("documentation changed last_request: %v", err)
		}
		credential, err := service.Resolve(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT "last_request" FROM "apikey" WHERE "id"=?`, keyID).Scan(&last); err != nil || !last.Valid {
			t.Fatalf("credential use did not record last_request: %v", err)
		}
		limit, err := credential.ACL.Policy(ctx, check)
		if err != nil || limit.All || !limit.Allows("alice") || limit.Allows("bob") {
			t.Fatalf("wrong record policy: %#v, %v", limit, err)
		}
		accessible, more, err := service.recordPage(ctx, limit, []string{"alice", "bob"}, "AL", 1)
		if err != nil || more || len(accessible) != 1 || accessible[0].ID != "alice" {
			t.Fatalf("scoped record search = %+v, hasMore = %v, %v", accessible, more, err)
		}
		if credential.ACL.Can(ctx, authorization.ActionAccess("users", "delete")) {
			t.Fatal("credential gained an undelegated action")
		}
		path := route + "/" + keyID
		if credential.System {
			path = route + "/" + issued.Data.Key.IdentityID
		}
		invoke("POST", path+"/rotate", "", secret, 403)
		var rotated keyResult
		if err := json.Unmarshal(invoke("POST", path+"/rotate", "", "", 200), &rotated); err != nil {
			t.Fatal(err)
		}
		if rotated.Data.Key.ID != keyID || rotated.Data.Secret == secret || rotated.Data.Secret == "" {
			t.Fatal("rotation did not retain identity and replace the secret")
		}
		if allowed, err := service.CanReadDocs(req); err != nil || allowed {
			t.Fatalf("previous secret still accepted: %v, %v", allowed, err)
		}
		next := credentialRequest(rotated.Data.Secret)
		if allowed, err := service.CanReadDocs(next); err != nil || !allowed {
			t.Fatalf("new secret refused: %v, %v", allowed, err)
		}
		if credential.System {
			invoke("PATCH", path, `{"name":"updated","ownerId":"alice"}`, "", 200)
			invoke("GET", route+`?q=updated`, "", "", 200)
			invoke("POST", path+"/disable", "", "", 200)
		} else {
			invoke("GET", "/api/apiKeys/members?keyId="+keyID, "", "", 200)
			invoke("DELETE", "/api/apiKeys/members/"+keyID, "", "", 204)
		}
		if allowed, err := service.CanReadDocs(next); err != nil || allowed {
			t.Fatalf("revoked secret still accepted: %v, %v", allowed, err)
		}
		if credential.System {
			invoke("POST", path+"/enable", "", "", 200)
			invoke("PUT", path+"/permissions", `{"permissions":{"grants":[]}}`, "", 200)
			updated, err := service.Resolve(next)
			if err != nil || updated.ACL.Can(ctx, check) {
				t.Fatalf("system ACL did not narrow: %v", err)
			}
			invoke("GET", path+"/events", "", "", 200)
			invoke("DELETE", path, "", "", 204)
		}
	}
	picker := invoke("GET", "/api/apiKeys/scopeRecords?resource=users&action=view&scope=user&id=alice", "", "", 200)
	var selected struct {
		Data []recordView `json:"data"`
	}
	if err := json.Unmarshal(picker, &selected); err != nil || len(selected.Data) != 1 || selected.Data[0].ID != "alice" {
		t.Fatalf("scope picker = %s, %v", picker, err)
	}
	paired := authorization.ActionAccess("pairedUsers", "view")
	if err := acl.Register(paired, authorization.ActionOptions{CredentialAllowed: true, DataScopes: []authorization.DataScope{
		{Key: "reviewers", Collection: "user", Operation: "read"},
		{Key: "authors", Collection: "user", Operation: "read"},
	}}); err != nil {
		t.Fatal(err)
	}
	var scoped keyResult
	if err := json.Unmarshal(invoke("POST", "/api/apiKeys", `{"name":"paired","expiresInDays":10,"permissions":{"grants":[{"resource":{"type":"resource","id":"pairedUsers"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"reviewers":{"type":"records","ids":["alice"]},"authors":{"type":"records","ids":["bob"]}}}}]}]}}`, "", 201), &scoped); err != nil {
		t.Fatal(err)
	}
	credential, err := service.Resolve(credentialRequest(scoped.Data.Secret))
	if err != nil {
		t.Fatal(err)
	}
	for _, slot := range []struct{ name, allowed, denied string }{{"reviewers", "alice", "bob"}, {"authors", "bob", "alice"}} {
		policy, err := credential.ACL.SlotPolicy(ctx, paired, slot.name)
		if err != nil || !policy.Allows(slot.allowed) || policy.Allows(slot.denied) {
			t.Fatalf("incorrect record ceiling for slot %q: %+v, %v", slot.name, policy, err)
		}
	}
	invoke("DELETE", "/api/apiKeys/"+scoped.Data.Key.ID, "", "", 204)
	invoke("GET", "/api/apiKeys/members?q=example&idleDays=8", "", "", 200)
	var rules struct {
		Data struct {
			Configuration struct {
				Revision string `json:"revision"`
			} `json:"configuration"`
		} `json:"data"`
	}
	if err := json.Unmarshal(invoke("GET", "/api/apiKeys/rules", "", "", 200), &rules); err != nil {
		t.Fatal(err)
	}
	const idleRule = "apiKeys.idleDisableDays"
	previous, err := config.LoadStore(ctx, db, rulePaths)
	if err != nil {
		t.Fatal(err)
	}
	invoke("PATCH", "/api/apiKeys/rules", `{"revision":"`+rules.Data.Configuration.Revision+`","idleDisableDays":8}`, "", 200)
	t.Cleanup(func() {
		ctx := context.Background()
		current, err := config.LoadStore(ctx, db, rulePaths)
		if err != nil {
			t.Fatal(err)
		}
		_, err = config.UpdateStore(ctx, db, rulePaths, current.Revision, "root-user", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
			return map[string]json.RawMessage{idleRule: previous.Entries[idleRule].Value}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	unused := issueKey("/api/apiKeys")
	used := issueKey("/api/apiKeys")
	createdAt := time.Now().AddDate(0, 0, -10)
	lastUsed := createdAt.Add(24*time.Hour).Truncate(time.Second).Add(123 * time.Millisecond)
	mustSQL(`UPDATE "apikey" SET "created_at"=? WHERE "id"=?`, service.dateValue(createdAt), unused.Data.Key.ID)
	mustSQL(`UPDATE "apikey" SET "created_at"=?,"last_request"=? WHERE "id"=?`, service.dateValue(createdAt), service.dateValue(lastUsed), used.Data.Key.ID)
	for _, idle := range []keyResult{unused, used} {
		filtered := invoke("GET", "/api/apiKeys/members?idleDays=8&keyId="+idle.Data.Key.ID, "", "", 200)
		if !strings.Contains(string(filtered), idle.Data.Key.ID) {
			t.Fatalf("member idle filter did not find issued key: %s", filtered)
		}
	}
	sweep, err := service.SweepIdle(ctx)
	if err != nil || sweep["disabled"] != 2 {
		t.Fatalf("idle sweep = %v, %v", sweep, err)
	}
	for _, idle := range []keyResult{unused, used} {
		inspected, err := service.InspectKey(ctx, idle.Data.Key.ID)
		if err != nil || inspected == nil || inspected.State != "disabled" {
			t.Fatalf("inspect swept key: %+v, %v", inspected, err)
		}
		if allowed, err := service.CanReadDocs(credentialRequest(idle.Data.Secret)); err != nil || allowed {
			t.Fatalf("idle secret still accepted: %v, %v", allowed, err)
		}
		invoke("HEAD", "/api/apiKeys/"+idle.Data.Key.ID, "", "", 200)
	}
}
