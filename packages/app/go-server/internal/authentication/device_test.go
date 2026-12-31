package authentication

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

func deviceTestDB(t *testing.T, postgres bool) *sql.DB {
	t.Helper()
	definition := config.Database{Dialect: "sqlite", Filename: filepath.Join(t.TempDir(), "device.sqlite")}
	open := func() *sql.DB {
		manager, err := database.NewManager(definition, t.TempDir())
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
	if postgres {
		socket := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if socket == "" {
			t.Skip("requires the isolated PostgreSQL reference database")
		}
		definition = config.Database{Dialect: "postgres", Host: socket, Port: 5432, Username: os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), Database: "postgres"}
		admin := open()
		definition.Database = "device_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+definition.Database+" TEMPLATE nocobase_reference"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := admin.ExecContext(context.Background(), "DROP DATABASE "+definition.Database); err != nil {
				t.Error(err)
			}
		})
	}
	db := open()
	if !postgres {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestDeviceGrantLifecycle(t *testing.T) {
	for _, dialect := range []string{"SQLite", "Postgres"} {
		t.Run(dialect, func(t *testing.T) {
			testDeviceGrantLifecycle(t, deviceTestDB(t, dialect == "Postgres"))
		})
	}
}

func TestPostgresSharedDeviceGrant(t *testing.T) {
	testDeviceGrantStorage(t, deviceTestDB(t, true), true)
}

func testDeviceGrantLifecycle(t *testing.T, db *sql.DB) {
	t.Helper()
	testDeviceGrantStorage(t, db, false)
}

func testDeviceGrantStorage(t *testing.T, db *sql.DB, shared bool) {
	t.Helper()
	const origin = "https://app.example.org:8443"
	const device = "/api/auth/device"
	owner, other := "device-owner", "device-other"
	name := "device"
	opts := Options{Secret: fixtureSecret, AppName: "Main", BasePath: "/main", PublicOrigin: origin, BearerEnabled: true}
	if shared {
		opts.Caching = sessionTestCache(t, t.TempDir())
		opts.secondaryOnlySessions = true
	}
	if database.IsOracle(db) {
		prefix := uuid.NewString()[:8] + "-"
		owner, other = prefix+owner, prefix+other
		name = prefix + name
		opts.GenerateID = func() (string, error) { return prefix + uuid.NewString(), nil }
		defer func() {
			if _, err := db.Exec(`DELETE FROM "config_entries" WHERE "path" = ?`, deviceSettingPrefix+name+".enabled"); err != nil {
				t.Error(err)
			}
			for _, query := range []string{
				`DELETE FROM "device_code" WHERE "id" LIKE ?`,
				`DELETE FROM "session" WHERE "id" LIKE ?`,
				`DELETE FROM "user" WHERE "id" LIKE ?`,
			} {
				if _, err := db.Exec(query, prefix+"%"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	opts.DeviceAuthenticators = map[string]map[string]any{name: {
		"type": "device-authorization", "clientIds": []any{"nocobase-cli", "another-cli"},
		"verificationUri": "/authorize", "expiresIn": "3 minutes", "interval": "5s",
	}}
	s, err := New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	mux := http.NewServeMux()
	s.Register(mux)
	cookies := make(map[string]*http.Cookie)
	for _, actor := range []string{owner, other} {
		execFixture(t, db, `INSERT INTO "user" ("id", "name", "email", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?)`,
			actor, actor, actor+"@example.org", s.dateValue(now), s.dateValue(now))
		browser, err := s.newSession(httptest.NewRequest("GET", origin, nil), actor, true, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.storeSession(t.Context(), tx, *browser); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		cookies[actor] = &http.Cookie{Name: s.SessionCookieName(), Value: signCookie(fixtureSecret, browser.Token)}
	}
	call := func(method, endpoint, actor string, parameters map[string]string, form bool) *httptest.ResponseRecorder {
		var body, media string
		if form {
			values := make(url.Values)
			for key, value := range parameters {
				values.Set(key, value)
			}
			body, media = values.Encode(), "application/x-www-form-urlencoded"
		} else if parameters != nil {
			encoded, _ := json.Marshal(parameters)
			body, media = string(encoded), "application/json"
		}
		r := httptest.NewRequest(method, origin+endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", media)
		r.Header.Set("Origin", origin)
		if cookie := cookies[actor]; cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	read := func(w *httptest.ResponseRecorder, status int) map[string]any {
		t.Helper()
		if w.Code != status {
			t.Fatalf("expected %d, got %d: %s", status, w.Code, w.Body.String())
		}
		var answer map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	checkFault := func(w *httptest.ResponseRecorder, status int, fault string) {
		t.Helper()
		if answer := read(w, status); answer["error"] != fault {
			t.Fatalf("expected %s, got %+v", fault, answer)
		}
	}
	issue := func(bound string) (string, string) {
		t.Helper()
		w := call("POST", device+"/code", "", map[string]string{"client_id": "nocobase-cli", "user_id": bound, "scope": "read write"}, true)
		answer := read(w, 200)
		code, userCode := answer["device_code"].(string), answer["user_code"].(string)
		if len(code) != 40 || len(userCode) != 8 || w.Header().Get("Cache-Control") != "no-store" ||
			answer["verification_uri"] != origin+"/main/authorize" || answer["verification_uri_complete"] != origin+"/main/authorize?user_code="+userCode ||
			answer["expires_in"] != float64(180) || answer["interval"] != float64(5) {
			t.Fatalf("unexpected issuance metadata: %+v", answer)
		}
		return code, userCode
	}
	verify := func(userCode, actor string) *httptest.ResponseRecorder {
		return call("GET", device+"?user_code="+url.QueryEscape(userCode), actor, nil, false)
	}
	decide := func(action, userCode, actor string) *httptest.ResponseRecorder {
		return call("POST", device+"/"+action, actor, map[string]string{"userCode": userCode}, false)
	}
	poll := func(code, client string) *httptest.ResponseRecorder {
		return call("POST", device+"/token", "", map[string]string{"device_code": code, "client_id": client, "grant_type": deviceGrantType}, true)
	}

	checkFault(call("POST", device+"/code", "", map[string]string{"client_id": "unknown"}, false), 400, "invalid_client")
	code, userCode := issue("")
	checkFault(poll(code, "another-cli"), 400, "invalid_grant")
	checkFault(poll(code, "nocobase-cli"), 400, "authorization_pending")
	checkFault(poll(code, "nocobase-cli"), 400, "slow_down")
	if guest := read(verify(userCode, ""), 200); len(guest) != 2 || guest["status"] != "pending" {
		t.Fatalf("unexpected public grant status: %+v", guest)
	}
	checkFault(decide("approve", userCode, ""), 401, "unauthorized")
	checkFault(decide("approve", userCode, owner), 400, "invalid_request")
	formatted := strings.ToLower(userCode[:4] + "-" + userCode[4:])
	if review := read(verify(formatted, owner), 200); review["client_id"] != "nocobase-cli" || review["scope"] != "read write" {
		t.Fatalf("claiming owner could not review metadata: %+v", review)
	}
	if review := read(verify(userCode, other), 200); len(review) != 2 || review["status"] != "pending" {
		t.Fatalf("other user saw private grant metadata: %+v", review)
	}
	checkFault(decide("approve", userCode, other), 403, "access_denied")
	checkFault(decide("deny", userCode, other), 403, "access_denied")
	if response := read(decide("approve", formatted, owner), 200); response["success"] != true {
		t.Fatal("owner could not approve grant")
	}
	checkFault(decide("deny", userCode, owner), 400, "invalid_request")
	now = now.Add(5 * time.Second)
	polls := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { polls <- poll(code, "nocobase-cli") }()
	}
	first, second := <-polls, <-polls
	if first.Code != 200 {
		first, second = second, first
	}
	issued := read(first, 200)
	checkFault(second, 400, "invalid_grant")
	token, _ := issued["access_token"].(string)
	if token == "" || issued["token_type"] != "Bearer" || issued["scope"] != "read write" || len(first.Result().Cookies()) != 0 {
		t.Fatalf("invalid bearer response: %+v", issued)
	}
	bearer := make(http.Header)
	bearer.Set("Authorization", "Bearer "+token)
	identity, err := s.Identity(t.Context(), bearer)
	if err != nil || identity == nil || identity.UserID != owner {
		t.Fatalf("bearer did not identify owner: %v, %v", identity, err)
	}
	if shared {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM "session" WHERE user_id=?`, owner).Scan(&count); err != nil || count != 0 {
			t.Fatal("device grant persisted a cache-only session", err)
		}
	}
	logout := httptest.NewRequest("POST", origin+"/api/auth/sign-out", nil)
	logout.Header = bearer
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, logout)
	read(response, 200)
	if remaining, err := s.Identity(t.Context(), bearer); err != nil || remaining != nil {
		t.Fatalf("bearer survived sign-out: %v, %v", remaining, err)
	}

	deniedCode, deniedUserCode := issue(owner)
	read(verify(deniedUserCode, other), 200)
	checkFault(decide("deny", deniedUserCode, other), 403, "access_denied")
	read(decide("deny", deniedUserCode, owner), 200)
	checkFault(poll(deniedCode, "nocobase-cli"), 400, "access_denied")
	checkFault(poll(deniedCode, "nocobase-cli"), 400, "invalid_grant")

	expiredCode, expiredUserCode := issue(owner)
	now = now.Add(181 * time.Second)
	checkFault(verify(expiredUserCode, owner), 400, "expired_token")
	checkFault(decide("approve", expiredUserCode, owner), 400, "expired_token")
	checkFault(poll(expiredCode, "nocobase-cli"), 400, "expired_token")
	checkFault(poll(expiredCode, "nocobase-cli"), 400, "invalid_grant")

	execFixture(t, db, `INSERT INTO "config_entries" ("path", "value", "updated_at") VALUES (?, 'false', ?)`, deviceSettingPrefix+name+".enabled", s.dateValue(now))
	if disabled := call("POST", device+"/code", "", map[string]string{"client_id": "nocobase-cli"}, false); disabled.Code != 404 {
		t.Fatalf("disabled authenticator remained callable: %d", disabled.Code)
	}
}
