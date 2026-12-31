package authentication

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

	"github.com/google/uuid"

	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func TestLegacyKeyManagementSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy-keys.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := stockdb.Install(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exerciseLegacyKeyManagement(t, db)
}

func TestLegacyKeyManagementPostgres(t *testing.T) {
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
	name := "nb_legacykeys_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedTemplate := `"` + strings.ReplaceAll(template, `"`, `""`) + `"`
	execFixture(t, admin, `CREATE DATABASE `+name+` TEMPLATE `+quotedTemplate)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	conf.Database = name
	exerciseLegacyKeyManagement(t, open(conf))
}

func exerciseLegacyKeyManagement(t *testing.T, db *sql.DB) {
	t.Helper()
	db.SetMaxOpenConns(1)
	now := time.Date(2026, 10, 29, 11, 0, 0, 0, time.UTC)
	const owner = "00000000000000000000000000000001"
	const other = "00000000000000000000000000000002"
	for id, token := range map[string]string{"legacy-owner": owner, "legacy-other": other} {
		execFixture(t, db, `INSERT INTO "user" (id,name,email,created_at,updated_at) VALUES(?,?,?,?,?)`, id, id, id+"@example.test", storedDate(now), storedDate(now))
		execFixture(t, db, `INSERT INTO session (id,user_id,token,created_at,updated_at,expires_at) VALUES(?,?,?,?,?,?)`, id+"-session", id, token, storedDate(now), storedDate(now), storedDate(now.Add(time.Hour)))
	}
	execFixture(t, db, `INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) VALUES('legacy-root','root','[]','2026-01-01','2026-01-01') ON CONFLICT (key) DO NOTHING`)
	execFixture(t, db, `INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES('legacy-root-assignment','user','legacy-owner','root','2026-01-01','2026-01-01')`)

	cfg := config.Config{Auth: config.Auth{Authenticators: map[string]map[string]any{"api-key": {"type": "api-key", "enabled": true}}}}
	opts := Options{Secret: fixtureSecret, BearerEnabled: true, PublicOrigin: "https://example.test", LegacyAPIKeys: legacyAPIKeyOptions(cfg)}
	svc, err := New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	svc.now = func() time.Time { return now }
	mux := http.NewServeMux()
	keys := apikeys.New(db, authorization.New(db), cfg)
	if err := keys.Register(mux, nil); err != nil {
		t.Fatal(err)
	}
	svc.SetLegacyKeyPolicy(keys.LegacyOwnKeyPolicy)
	svc.Register(mux)

	call := func(method, path, body, bearer, key string, status int) map[string]json.RawMessage {
		t.Helper()
		r := httptest.NewRequest(method, "https://example.test"+legacyKeyPath+path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if key != "" {
			r.Header.Set("X-API-Key", key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		var value map[string]json.RawMessage
		if w.Header().Get("Content-Type") == "application/json" {
			if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
				t.Fatal(err)
			}
		}
		return value
	}
	check := func(response map[string]json.RawMessage, key, expected string) {
		t.Helper()
		if string(response[key]) != expected {
			t.Fatalf("%s = %s, want %s", key, response[key], expected)
		}
	}
	t.Setenv("API_KEYS_ALLOW_SAME_AS_ME", "false")
	check(call("POST", "create", `{"name":"no"}`, owner, "", 403), "code", `"SAME_AS_ME_DISABLED"`)
	t.Setenv("API_KEYS_ALLOW_SAME_AS_ME", "true")
	t.Setenv("API_KEYS_IDLE_DISABLE_DAYS", "8")
	check(call("POST", "create", `{"name":"no"}`, other, "", 403), "code", `"API_KEY_CREATION_FORBIDDEN"`)
	check(call("POST", "create", `{"name":"no","permissions":{}}`, owner, "", 400), "code", `"SERVER_ONLY_PROPERTY"`)
	check(call("POST", "create", `{"name":"no","userId":"legacy-owner"}`, owner, "", 401), "code", `"UNAUTHORIZED_SESSION"`)
	check(call("POST", "create", `{"name":"no","expiresIn":86399}`, owner, "", 400), "code", `"EXPIRES_IN_IS_TOO_SMALL"`)
	check(call("POST", "create", `{"name":"no","metadata":{}}`, owner, "", 400), "code", `"METADATA_DISABLED"`)
	check(call("GET", "list", "", "", "", 401), "code", `"UNAUTHORIZED"`)
	check(call("GET", "list?limit=-1", "", owner, "", 400), "code", `"VALIDATION_ERROR"`)

	issued := call("POST", "create", `{"name":"Zulu","prefix":"pre-","expiresIn":86400}`, owner, "", 200)
	check(issued, "referenceId", `"legacy-owner"`)
	check(issued, "configId", `"default"`)
	check(issued, "expiresAt", `"2026-10-30T11:00:00.000Z"`)
	check(issued, "rateLimitEnabled", "false")
	check(issued, "rateLimitTimeWindow", "86400000")
	check(issued, "rateLimitMax", "10")
	check(issued, "metadata", "null")
	var id, secret string
	if json.Unmarshal(issued["id"], &id) != nil || json.Unmarshal(issued["key"], &secret) != nil || !strings.HasPrefix(secret, "pre-") || len(secret) != 68 {
		t.Fatal("issue did not return a compatible credential")
	}
	var hash string
	if err := db.QueryRow(`SELECT key FROM apikey WHERE id = ?`, id).Scan(&hash); err != nil || hash != legacyKeyHash(secret) || hash == secret {
		t.Fatal("unexpected stored credential hash")
	}
	checked := call("GET", "get?id="+id, "", owner, "", 200)
	check(checked, "key", "")
	check(checked, "metadata", `{"idleDisableDays":8}`)
	const oldMetadata = `"{\"idleDisableDays\":8,\"description\":\"adopted\"}"`
	execFixture(t, db, `UPDATE apikey SET metadata = ? WHERE id = ?`, oldMetadata, id)
	check(call("GET", "get?id="+id, "", owner, "", 200), "metadata", `{"idleDisableDays":8,"description":"adopted"}`)
	var repaired string
	if err := db.QueryRow(`SELECT metadata FROM apikey WHERE id = ?`, id).Scan(&repaired); err != nil || repaired != `{"idleDisableDays":8,"description":"adopted"}` {
		t.Fatalf("legacy metadata was not repaired: %q (%v)", repaired, err)
	}

	byID := `{"keyId":"` + id + `"}`
	signedCookie := &http.Cookie{Name: svc.SessionCookieName(), Value: signCookie(fixtureSecret, owner)}
	readWithCookie := fetch(mux, http.MethodGet, legacyKeyPath+"get?id="+id, "", "", signedCookie)
	checkResponse(t, readWithCookie, 200, `"name":"Zulu"`)
	forgedOrigin := fetch(mux, http.MethodPost, legacyKeyPath+"delete", byID, "https://not-the-app.example", signedCookie)
	checkResponse(t, forgedOrigin, 403, `"code":"INVALID_ORIGIN"`)
	for _, req := range []struct{ method, path, body string }{
		{"POST", "create", `{"name":"no"}`}, {"GET", "get?id=" + id, ""}, {"GET", "list", ""},
		{"POST", "update", byID}, {"POST", "delete", byID},
	} {
		check(call(req.method, req.path, req.body, "", secret, 403), "code", `"API_KEY_SESSION_FORBIDDEN"`)
		check(call(req.method, req.path, req.body, owner, secret, 403), "code", `"API_KEY_SESSION_FORBIDDEN"`)
	}
	check(call("GET", "get?id="+id, "", other, "", 404), "code", `"KEY_NOT_FOUND"`)
	check(call("POST", "delete", byID, other, "", 404), "code", `"KEY_NOT_FOUND"`)
	check(call("POST", "update", byID, other, "", 404), "code", `"KEY_NOT_FOUND"`)
	check(call("POST", "update", byID, owner, "", 400), "code", `"NO_VALUES_TO_UPDATE"`)
	changed := call("POST", "update", `{"keyId":"`+id+`","name":"Beta","enabled":false,"expiresIn":null}`, owner, "", 200)
	check(changed, "name", `"Beta"`)
	check(changed, "enabled", "false")
	check(changed, "expiresAt", "null")
	check(changed, "key", "")
	check(call("GET", "list", "", owner, secret, 401), "code", `"KEY_DISABLED"`)

	t.Setenv("API_KEYS_IDLE_DISABLE_DAYS", "0")
	second := call("POST", "create", `{"name":"Alpha","configId":"unspecified"}`, owner, "", 200)
	check(second, "configId", `"default"`)
	if err := json.Unmarshal(second["key"], &secret); err != nil {
		t.Fatal(err)
	}
	regularRequest := httptest.NewRequest(http.MethodGet, "/api/collections", nil)
	regularRequest.Header.Set(apikeys.Header, secret)
	credential, err := keys.Resolve(regularRequest)
	if err != nil || credential == nil || credential.Principal.ID != "legacy-owner" {
		t.Fatalf("legacy key did not authenticate through the app's regular key service: %v", err)
	}
	listed := call("GET", "list?limit=1&offset=1&sortBy=name&sortDirection=asc", "", owner, "", 200)
	check(listed, "total", `2`)
	check(listed, "limit", `1`)
	check(listed, "offset", `1`)
	var page []map[string]json.RawMessage
	if err := json.Unmarshal(listed["apiKeys"], &page); err != nil || len(page) != 1 {
		t.Fatalf("invalid page: %s (%v)", listed["apiKeys"], err)
	}
	check(page[0], "name", `"Beta"`)
	check(page[0], "key", "")
	check(call("GET", "list?limit=0", "", owner, "", 200), "apiKeys", `[]`)
	check(call("GET", "list", "", other, "", 200), "apiKeys", `[]`)
	check(call("POST", "delete", byID, owner, "", 200), "success", `true`)
	check(call("POST", "delete", byID, owner, "", 404), "code", `"KEY_NOT_FOUND"`)

	const toggle = "auth.authenticators.api-key.enabled"
	snapshot, err := config.LoadStore(t.Context(), db, []string{toggle})
	if err != nil {
		t.Fatal(err)
	}
	store, err := config.UpdateStore(t.Context(), db, []string{toggle}, snapshot.Revision, "legacy-owner", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{toggle: json.RawMessage("false")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	call("GET", "list", "", owner, "", 404)
	call("GET", "get?id="+id, "", owner, "", 404)
	call("POST", "create", `{"name":"no"}`, owner, "", 404)
	call("POST", "update", byID, owner, "", 404)
	call("POST", "delete", byID, owner, "", 404)
	if _, err := config.UpdateStore(t.Context(), db, []string{toggle}, store.Revision, "legacy-owner", func(config.StoreSnapshot) (map[string]json.RawMessage, error) {
		return map[string]json.RawMessage{toggle: json.RawMessage("true")}, nil
	}); err != nil {
		t.Fatal(err)
	}
	check(call("GET", "list?configId=default", "", owner, "", 200), "total", `1`)
}
