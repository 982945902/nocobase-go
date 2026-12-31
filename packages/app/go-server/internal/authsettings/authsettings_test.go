package authsettings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/stockdb"
	"nocobase.local/server/internal/stockmysql"
	"nocobase.local/server/internal/stockseeds"
	"nocobase.local/server/internal/users"
)

func TestManagementAndOAuth(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres", "mysql"} {
		t.Run(dialect, func(t *testing.T) { testManagementAndOAuth(t, stockDatabase(t, dialect), nil, nil, false) })
	}
	for _, fixture := range []struct {
		name, dialect string
		cacheOnly     bool
	}{{"redis", "sqlite", false}, {"postgresRedis", "postgres", true}} {
		t.Run(fixture.name, func(t *testing.T) {
			path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
			if path == "" {
				t.Skip("requires an isolated Redis Unix socket")
			}
			section := map[string]any{"default": "remote", "providers": map[string]any{
				"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}},
			}}
			scope := t.TempDir()
			open := func() *caching.Service {
				t.Helper()
				cache, err := caching.New(section, scope)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { cache.Close() })
				return cache
			}
			testManagementAndOAuth(t, stockDatabase(t, fixture.dialect), open(), open(), fixture.cacheOnly)
		})
	}
}

func stockDatabase(t *testing.T, dialect string) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Database{Dialect: "sqlite", Filename: "authsettings.sqlite"}
	if dialect == "postgres" {
		dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
		if dsn == "" {
			t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
		}
		pg, err := pgx.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		admin := stdlib.OpenDB(*pg)
		t.Cleanup(func() { admin.Close() })
		name := "authsettings_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		quoted := pgx.Identifier{name}.Sanitize()
		if _, err = admin.ExecContext(t.Context(), `CREATE DATABASE `+quoted+` TEMPLATE nocobase_reference`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, `DROP DATABASE `+quoted); err != nil {
				t.Error(err)
			}
		})
		cfg = config.Database{Dialect: "postgres", Host: pg.Host, Port: int(pg.Port), Username: pg.User, Password: pg.Password, Database: name}
	}
	if dialect == "mysql" {
		path := os.Getenv("NOCOBASE_AUTH_DEMO_MYSQL_DSN_FILE")
		if path == "" {
			t.Skip("requires an isolated MySQL or MariaDB fixture DSN file")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		dsn, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
		if err != nil || dsn.Net != "unix" || dsn.DBName != "nb_msettings" {
			t.Fatal("requires a local Unix socket DSN for the nb_msettings fixture")
		}
		cfg = config.Database{Name: "main", Connections: map[string]map[string]any{"main": {
			"dialect": "mysql", "socketPath": dsn.Addr, "username": dsn.User, "password": dsn.Passwd, "database": dsn.DBName,
		}}}
	}
	manager, err := database.NewManager(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if dialect == "sqlite" {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	if dialect == "mysql" {
		if _, err := stockmysql.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, query := range []string{
				`DELETE FROM verification WHERE identifier='authsettings.oauth.fixture'`,
				`DELETE FROM session WHERE user_id IN (SELECT id FROM "user" WHERE email='oidc-fixture-person@example.com')`,
				`DELETE FROM authorization_permission_set_assignments WHERE subject_type='user' AND subject_id IN (SELECT id FROM "user" WHERE email='oidc-fixture-person@example.com')`,
				`DELETE FROM account WHERE provider_id='fixture'`,
				`DELETE FROM "user" WHERE email='oidc-fixture-person@example.com'`,
				`DELETE FROM config_entries WHERE path LIKE 'auth.authenticators.fixture.%' OR path='auth.emailAndPassword.enabled'`,
			} {
				if _, err := db.ExecContext(ctx, query); err != nil {
					t.Error(err)
				}
			}
		})
	}
	if dialect != "postgres" {
		seedConfig := config.Config{InitialAdmin: config.InitialAdmin{Password: "authsettings-local-integration-only"}}
		runner, err := migration.New(db, migration.Options{Seeds: stockseeds.Seeds(seedConfig)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Seed(t.Context(), migration.SeedOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func testManagementAndOAuth(t *testing.T, db *sql.DB, cache, otherCache *caching.Service, cacheOnly bool) {
	ctx := t.Context()
	const origin = "http://localhost:13000"
	const secret = "integration-secret-never-returned"
	cfg := config.Config{App: config.App{PublicOrigin: origin, PublicBasePath: ""}, SecretKeys: []config.SecretKey{{Version: 1, Key: "development-exclusive-key-of-at-least-32-bytes"}}, Auth: config.Auth{Authenticators: map[string]map[string]any{"username": {"type": "username", "enabled": true}}}}
	opts := authentication.Options{Secret: secret, PublicOrigin: origin}
	if cacheOnly {
		cfg.Auth.Secret = secret
		cfg.Auth.EmailAndPassword.Enabled = true
		cfg.Auth.Settings = map[string]any{"session": map[string]any{"storeSessionInDatabase": false}}
		var err error
		opts, err = authentication.FromConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
	}
	opts.Caching = cache
	opts.ProviderAccountOperation = func(r *http.Request, operation, provider, account, user string) (any, bool, error) {
		return ProviderAccountOperation(r, db, cfg, operation, provider, account, user, Hooks{})
	}
	auth, err := authentication.New(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	acl := authorization.New(db)
	actor := func(r *http.Request) (authorization.Principal, error) {
		id, err := auth.BrowserOnly(r)
		if err != nil {
			return authorization.Principal{}, err
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: id.UserID}, nil
	}
	permissions := func(r *http.Request) (*authorization.Permissions, error) {
		p, err := actor(r)
		if err != nil {
			return nil, err
		}
		return acl.Resolve(r.Context(), p)
	}
	mux := http.NewServeMux()
	auth.Register(mux)
	hooks := Hooks{BrowserPrincipal: actor, ExternalAuth: auth}
	if err := Register(mux, db, actor, permissions, acl, cfg, hooks); err != nil {
		t.Fatal(err)
	}
	root := ""
	if err := db.QueryRowContext(ctx, `SELECT subject_id FROM authorization_permission_set_assignments WHERE permission_set_key='root' LIMIT 1`).Scan(&root); err != nil {
		t.Fatal(err)
	}
	signin := httptest.NewRecorder()
	_, err = auth.FinishExternalSignIn(signin, httptest.NewRequest("GET", origin+"/api/auth/get-session", nil), root, true)
	if err != nil {
		t.Fatal(err)
	}
	cookies := signin.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("session cookie missing: %s", signin.Body)
	}
	if database.IsMySQL(db) {
		req := httptest.NewRequest("GET", origin+"/api/auth/get-session", nil)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		identity, err := auth.BrowserOnly(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := db.ExecContext(ctx, `DELETE FROM session WHERE id=?`, identity.SessionID); err != nil {
				t.Error(err)
			}
		})
	}
	send := func(method, path string, body any, cookies []*http.Cookie) *httptest.ResponseRecorder {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, origin+path, strings.NewReader(string(raw))).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if method == http.MethodPost && strings.HasPrefix(path, "/api/users/") {
			req.Header.Set("Idempotency-Key", fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()))
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		return res
	}
	response := func(res *httptest.ResponseRecorder, code int) map[string]any {
		t.Helper()
		if res.Code != code {
			t.Fatalf("status %d, expected %d: %s", res.Code, code, res.Body)
		}
		if code == http.StatusNoContent {
			return nil
		}
		var result map[string]any
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	const settingsPath = "/api/authentication/settings"
	const authenticatorsPath = settingsPath + "/authenticators"
	unauthenticated := send("GET", settingsPath, nil, nil)
	if unauthenticated.Code != 401 {
		t.Fatalf("anonymous settings status = %d", unauthenticated.Code)
	}
	settings := response(send("GET", settingsPath, nil, cookies), 200)
	wantStorage := "database"
	if cacheOnly {
		wantStorage = "cache"
	}
	if got := record(record(record(settings["data"])["session"])["storage"])["value"]; got != wantStorage {
		t.Fatalf("session storage = %v, want %s", got, wantStorage)
	}
	revision := text(record(record(settings["data"])["configuration"])["revision"])
	response(send("PATCH", settingsPath, map[string]any{"revision": revision, "passwordSignIn": false}, cookies), 400)
	var fixture *httptest.Server
	fixture = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("refresh_token") != "provider-refresh-token" {
					w.WriteHeader(401)
					return
				}
				fmt.Fprint(w, `{"access_token":"refreshed-access-token","refresh_token":"rotated-refresh-token","token_type":"Bearer","expires_in":180,"scope":"email"}`)
				return
			}
			if r.Form.Get("code") == "nocobase-connection-test" {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			if r.Form.Get("code_verifier") == "" {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			switch r.Form.Get("code") {
			case "link-code":
				fmt.Fprint(w, `{"access_token":"provider-link-token","token_type":"Bearer"}`)
				return
			case "case-variant-code":
				fmt.Fprint(w, `{"access_token":"provider-case-variant-token","token_type":"Bearer"}`)
				return
			case "fixture-code":
			default:
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"provider-access-token","token_type":"Bearer","refresh_token":"provider-refresh-token","scope":"openid profile email"}`)
		case "/profile":
			if r.Header.Get("Authorization") == "Bearer provider-link-token" {
				fmt.Fprint(w, `{"sub":"linked-account","name":"Linked Profile","email":"other@example.com"}`)
				return
			}
			if r.Header.Get("Authorization") == "Bearer provider-case-variant-token" {
				fmt.Fprint(w, `{"sub":"Fixture-person","name":"Another Profile","email":"oidc-fixture-person@example.com","email_verified":true}`)
				return
			}
			if r.Header.Get("Authorization") != "Bearer provider-access-token" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"sub":"fixture-person","name":"Fixture Person","email":"oidc-fixture-person@example.com","email_verified":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fixture.Close()
	providerValues := map[string]any{"clientId": "fixture-client", "clientSecret": secret, "authorizationUrl": fixture.URL + "/authorize", "tokenUrl": fixture.URL + "/token", "userInfoUrl": fixture.URL + "/profile"}
	created := response(send("POST", authenticatorsPath, map[string]any{"revision": revision, "name": "fixture", "type": "oidc", "values": providerValues}, cookies), 201)
	if record(created["data"])["status"] != "active" {
		t.Fatalf("authenticator creation = %v", created)
	}
	listing := send("GET", authenticatorsPath, nil, cookies)
	if strings.Contains(listing.Body.String(), secret) || !strings.Contains(listing.Body.String(), `"clientSecret":true`) {
		t.Fatalf("authenticator secrets not correctly redacted")
	}
	revision = text(record(record(response(listing, 200)["meta"])["configuration"])["revision"])
	response(send("PATCH", authenticatorsPath+"/fixture", map[string]any{"revision": revision, "values": map[string]any{"label": "Fixture sign-in"}}, cookies), 200)
	listing = send("GET", authenticatorsPath, nil, cookies)
	revision = text(record(record(response(listing, 200)["meta"])["configuration"])["revision"])
	startedProbe := response(send("POST", authenticatorsPath+"/fixture/test", map[string]any{}, cookies), 200)
	if record(startedProbe["data"])["ok"] != true {
		t.Fatalf("probe = %v", startedProbe)
	}
	if otherCache != nil {
		counter, err := otherCache.GetCounter("authenticator-connection-tests", "")
		if err != nil {
			t.Fatal(err)
		}
		count, err := counter.Increment(ctx, root, 9, time.Minute)
		if err != nil || count.Count != 10 {
			t.Fatalf("shared probe count = %+v, %v", count, err)
		}
		response(send("POST", authenticatorsPath+"/fixture/test", map[string]any{}, cookies), 429)
	}
	response(send("PATCH", authenticatorsPath+"/fixture", map[string]any{"revision": revision, "values": map[string]any{"tokenUrl": "https://another-provider.example/token"}}, cookies), 400)
	discovered := response(send("GET", "/api/authentication/providers", nil, cookies), 200)
	if providers, ok := discovered["data"].([]any); !ok || len(providers) != 1 || record(providers[0])["id"] != "fixture" || record(providers[0])["label"] != "Fixture sign-in" {
		t.Fatalf("provider discovery = %v", discovered)
	}
	entries, err := SignIn(ctx, db, cfg, "en-US", hooks)
	if err != nil || len(entries) != 1 || entries[0]["provider"] != "fixture" {
		t.Fatalf("sign-in entries = %v, %v", entries, err)
	}
	start := send("POST", "/api/auth/sign-in/social", map[string]any{"provider": "fixture", "callbackURL": "/finished"}, nil)
	outbound, err := url.Parse(text(response(start, 200)["url"]))
	if err != nil {
		t.Fatal(err)
	}
	if outbound.Query().Get("code_challenge") == "" || outbound.Query().Get("state") == "" {
		t.Fatal("authorization URL is missing state or PKCE")
	}
	state := outbound.Query().Get("state")
	if cache != nil {
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM verification WHERE id=?`, state).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("OAuth SQL state rows = %d, %v", rows, err)
		}
	}
	callback := "/api/auth/callback/fixture?code=fixture-code&state=" + state
	stateCookies := start.Result().Cookies()
	response(send("GET", callback, nil, nil), 400)
	completed := send("GET", callback, nil, stateCookies)
	if completed.Code != 302 || completed.Header().Get("Location") != origin+"/finished" {
		t.Fatalf("OAuth callback = %d %s", completed.Code, completed.Body)
	}
	response(send("GET", callback, nil, stateCookies), 400)
	variant := send("POST", "/api/auth/sign-in/social", map[string]any{"provider": "fixture", "callbackURL": "/finished", "errorCallbackURL": "/failed"}, nil)
	variantURL, err := url.Parse(text(response(variant, 200)["url"]))
	if err != nil {
		t.Fatal(err)
	}
	variantReply := send("GET", "/api/auth/callback/fixture?code=case-variant-code&state="+variantURL.Query().Get("state"), nil, variant.Result().Cookies())
	if variantReply.Code != 302 || !strings.HasPrefix(variantReply.Header().Get("Location"), origin+"/failed?error=account_") {
		t.Fatalf("a case-variant OAuth subject was accepted: %d %s", variantReply.Code, variantReply.Header().Get("Location"))
	}
	var accountID, access string
	if err := db.QueryRowContext(ctx, `SELECT id, access_token FROM account WHERE provider_id='fixture' AND account_id='fixture-person'`).Scan(&accountID, &access); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(access, tokenBindingPrefix) || !strings.Contains(access, ".nbs1.") || strings.Contains(access, "provider-access-token") {
		t.Fatal("OAuth access token stored without encryption")
	}
	selection := map[string]any{"accountId": accountID}
	response(send("POST", "/api/auth/get-access-token", selection, cookies), 400)
	accountCookies := completed.Result().Cookies()
	fromSession := response(send("POST", "/api/auth/get-access-token", selection, accountCookies), 200)
	if fromSession["accessToken"] != "provider-access-token" || len(fromSession["scopes"].([]any)) != 3 {
		t.Fatalf("unexpected access response: %v", fromSession)
	}
	refreshed := response(send("POST", "/api/auth/refresh-token", selection, accountCookies), 200)
	if refreshed["accessToken"] != "refreshed-access-token" || refreshed["refreshToken"] != "rotated-refresh-token" || refreshed["scope"] != "openid,profile,email" || text(refreshed["accessTokenExpiresAt"]) == "" {
		t.Fatalf("unexpected refresh response: %v", refreshed)
	}
	fromSession = response(send("POST", "/api/auth/get-access-token", selection, accountCookies), 200)
	if fromSession["accessToken"] != "refreshed-access-token" {
		t.Fatal("refreshed token was not persisted")
	}
	wantExpiry, err := time.Parse(time.RFC3339Nano, text(refreshed["accessTokenExpiresAt"]))
	if err != nil {
		t.Fatal("invalid refresh response expiration")
	}
	storedExpiry, err := time.Parse(time.RFC3339Nano, text(fromSession["accessTokenExpiresAt"]))
	if err != nil || !storedExpiry.Equal(wantExpiry.Truncate(time.Millisecond)) {
		t.Fatalf("stored expiration = %v, want %v", storedExpiry, wantExpiry.Truncate(time.Millisecond))
	}
	link := send("POST", "/api/auth/link-social", map[string]any{"provider": "fixture", "callbackURL": "/linked", "disableRedirect": true}, cookies)
	linkURL, err := url.Parse(text(response(link, 200)["url"]))
	if err != nil {
		t.Fatal(err)
	}
	linked := send("GET", "/api/auth/callback/fixture?code=link-code&state="+linkURL.Query().Get("state"), nil, link.Result().Cookies())
	if linked.Code != 302 || linked.Header().Get("Location") != origin+"/linked" {
		t.Fatalf("Link callback = %d %s", linked.Code, linked.Body)
	}
	var owner string
	if err := db.QueryRowContext(ctx, `SELECT user_id FROM account WHERE provider_id='fixture' AND account_id='linked-account'`).Scan(&owner); err != nil || owner != root {
		t.Fatalf("account linked to %q, expected %q: %v", owner, root, err)
	}
	if cacheOnly {
		opts.Caching = otherCache
		peer, err := authentication.New(db, opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := users.Register(mux, db, actor, acl, users.Options{RevokeCachedSessions: auth.RevokeCachedSessions}); err != nil {
			t.Fatal(err)
		}
		var target string
		if err := db.QueryRowContext(ctx, `SELECT user_id FROM account WHERE id=?`, accountID).Scan(&target); err != nil {
			t.Fatal(err)
		}
		peerMux := http.NewServeMux()
		peer.Register(peerMux)
		assertSession := func(sessionCookies []*http.Cookie, active bool) {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, origin+"/api/auth/get-session", nil).WithContext(ctx)
			for _, cookie := range sessionCookies {
				req.AddCookie(cookie)
			}
			res := httptest.NewRecorder()
			peerMux.ServeHTTP(res, req)
			var reply map[string]json.RawMessage
			if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &reply) != nil || (len(reply["session"]) > 0) != active {
				t.Fatalf("peer session status = %d, expected active = %t", res.Code, active)
			}
		}
		issueSession := func() []*http.Cookie {
			t.Helper()
			res := httptest.NewRecorder()
			if _, err := peer.FinishExternalSignIn(res, httptest.NewRequest(http.MethodGet, origin+"/api/auth/get-session", nil).WithContext(ctx), target, true); err != nil {
				t.Fatal(err)
			}
			return res.Result().Cookies()
		}
		pending := send("POST", "/api/auth/link-social", map[string]any{"provider": "fixture", "callbackURL": "/linked", "errorCallbackURL": "/failed", "disableRedirect": true}, accountCookies)
		pendingURL, err := url.Parse(text(response(pending, 200)["url"]))
		if err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session WHERE user_id=?`, target).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("cache-only session SQL rows = %d, %v", rows, err)
		}
		userPath := "/api/users/" + target
		assertSession(accountCookies, true)
		response(send("POST", userPath+"/revokeSessions", nil, cookies), 204)
		assertSession(accountCookies, false)
		rejected := send("GET", "/api/auth/callback/fixture?code=link-code&state="+pendingURL.Query().Get("state"), nil, pending.Result().Cookies())
		if rejected.Code != 302 || rejected.Header().Get("Location") != origin+"/failed?error=account_not_linked" {
			t.Fatalf("revoked OAuth link callback status = %d", rejected.Code)
		}
		beforeDisable := issueSession()
		assertSession(beforeDisable, true)
		response(send("POST", userPath+"/disable", nil, cookies), 200)
		assertSession(beforeDisable, false)
		response(send("POST", userPath+"/enable", nil, cookies), 200)
		assertSession(beforeDisable, false)
		beforeReset := issueSession()
		assertSession(beforeReset, true)
		response(send("POST", userPath+"/resetPassword", map[string]any{"password": "new-fixture-password"}, cookies), 204)
		assertSession(beforeReset, false)
	}
	response(send("PATCH", settingsPath, map[string]any{"revision": revision, "passwordSignIn": false}, cookies), 200)
	view := response(send("GET", authenticatorsPath, nil, cookies), 200)
	revision = text(record(record(view["meta"])["configuration"])["revision"])
	response(send("DELETE", authenticatorsPath+"/fixture?revision="+revision, nil, cookies), 400)
	response(send("PATCH", settingsPath, map[string]any{"revision": revision, "passwordSignIn": true}, cookies), 200)
	view = response(send("GET", authenticatorsPath, nil, cookies), 200)
	revision = text(record(record(view["meta"])["configuration"])["revision"])
	response(send("DELETE", authenticatorsPath+"/fixture?revision="+revision, nil, cookies), 200)
	if discovered := response(send("GET", "/api/authentication/providers", nil, cookies), 200); len(discovered["data"].([]any)) != 0 {
		t.Fatalf("deleted provider still discoverable: %v", discovered)
	}
}

func TestRefreshLeaseReclaimsExpiredOwner(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := stockDatabase(t, dialect)
			s := &service{db: db}
			ctx := t.Context()
			account := uuid.NewString()
			earliestExpiry := time.Now().Add(30 * time.Second).Truncate(time.Millisecond)
			release, err := s.leaseRefresh(ctx, account)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if _, err := s.leaseRefresh(ctx, account); err == nil {
				t.Fatal("a refresh lease was granted to a second owner")
			}
			leaseID := sha256.Sum256([]byte("authsettings.refresh." + account))
			key := hex.EncodeToString(leaseID[:])
			var storedExpiry database.UTCDateTime
			if err := db.QueryRowContext(ctx, `SELECT expires_at FROM verification WHERE id=?`, key).Scan(&storedExpiry); err != nil {
				t.Fatal(err)
			}
			expiry := parseOAuthTime(string(storedExpiry))
			if expiry.Before(earliestExpiry) || expiry.After(time.Now().Add(30*time.Second)) {
				t.Fatalf("lease expiration = %v, want 30 seconds after acquisition", expiry)
			}
			if _, err := db.ExecContext(ctx, `UPDATE verification SET expires_at=? WHERE id=?`, s.oauthDate(time.Now().Add(-time.Second)), key); err != nil {
				t.Fatal(err)
			}
			releaseNew, err := s.leaseRefresh(ctx, account)
			if err != nil {
				t.Fatal(err)
			}
			defer releaseNew()
			release()
			if _, err := s.leaseRefresh(ctx, account); err == nil {
				t.Fatalf("an old owner removed the replacement lease: %v", err)
			}
		})
	}
}
