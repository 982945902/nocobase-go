package authldap

import (
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/testldap"
	"nocobase.local/server/internal/testmysql"
	"nocobase.local/server/internal/testpg"
)

func loadConfig(t *testing.T, section string) config.Config {
	t.Helper()
	root := t.TempDir()
	code := filepath.Join(root, "dist")
	if err := os.Mkdir(code, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(code, "foundation-plugins.json"), []byte(`{"plugins":[{"packageName":"@nocobase/app-plugin-auth-ldap","server":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ldap.yml"), []byte(section), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Root: root, ConfigPath: "ldap.yml", BaseEnv: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func directoryFixture(t *testing.T, startTLS bool) (endpoint, ca string) {
	t.Helper()
	endpoint, ca, _, _ = testldap.Start(t, startTLS, false)
	return endpoint, ca
}

func directoryConfig(endpoint, ca string, startTLS bool) string {
	return fmt.Sprintf("ldap:\n  enabled: true\n  directoryType: openldap\n  url: %s\n  startTls: %t\n  tls:\n    ca: %s\n  bindDn: %s\n  bindPassword: %s\n  userSearch:\n    base: %s\n", endpoint, startTLS, ca, testldap.BindDN, testldap.BindPassword, testldap.Base)
}

func TestDirectoryTLSAndCredentialRefusals(t *testing.T) {
	for _, startTLS := range []bool{false, true} {
		t.Run(fmt.Sprint(startTLS), func(t *testing.T) {
			endpoint, ca := directoryFixture(t, startTLS)
			cfg := loadConfig(t, directoryConfig(endpoint, ca, startTLS))
			settings, issues := configSettings(cfg, false)
			if invalid := firstError(issues); invalid != nil {
				t.Fatal(invalid)
			}
			d := directory{settings}
			u, err := d.authenticate(context.Background(), " alice ", testldap.UserPassword)
			if err != nil || u.id != testldap.UUID || len(u.groups) != 1 || u.groups[0] != testldap.Group {
				t.Fatalf("authenticate = %#v, %v", u, err)
			}
			for _, username := range []string{"alice", "*)(uid=*)"} {
				_, err := d.authenticate(context.Background(), username, "incorrect")
				var failure *directoryFailure
				if !errors.As(err, &failure) || !failure.refused {
					t.Fatalf("credential result = %v", err)
				}
			}
			probe := d.probe(context.Background(), "alice")
			if !probe.OK || len(probe.Groups) != 1 || probe.Groups[0].DN != testldap.Group {
				t.Fatalf("probe = %#v", probe)
			}
			untrusted := settings.tlsConfig.Clone()
			untrusted.RootCAs = x509.NewCertPool()
			d.settings.tlsConfig = untrusted
			_, err = d.authenticate(context.Background(), "alice", testldap.UserPassword)
			var failure *directoryFailure
			if !errors.As(err, &failure) || failure.stage != "tls" || failure.refused {
				t.Fatalf("untrusted directory result = %v", err)
			}
		})
	}
}

func TestDirectoryMutualTLSAndDirectBind(t *testing.T) {
	endpoint, ca, clientCert, clientKey := testldap.Start(t, true, true)
	base := directoryConfig(endpoint, ca, true)
	base = strings.Replace(base, "  bindDn:", "    cert: "+clientCert+"\n    key: "+clientKey+"\n    passphrase: "+testldap.KeyPassphrase+"\n  bindDn:", 1)
	base += "  userDnTemplate: uid={{username}}," + testldap.Base + "\n"
	settings, issues := configSettings(loadConfig(t, base), false)
	if invalid := firstError(issues); invalid != nil {
		t.Fatal(invalid)
	}
	d := directory{settings}
	user, err := d.authenticate(t.Context(), "alice", testldap.UserPassword)
	if err != nil || user.id != testldap.UUID {
		t.Fatalf("direct bind with client certificate: %s %v", user.id, err)
	}
	d.settings.tlsConfig = settings.tlsConfig.Clone()
	d.settings.tlsConfig.Certificates = nil
	_, err = d.authenticate(t.Context(), "alice", testldap.UserPassword)
	var failure *directoryFailure
	if !errors.As(err, &failure) || failure.code != "CLIENT_CERT_REQUIRED" {
		t.Fatalf("missing client certificate: %v", err)
	}
}

func TestActiveDirectoryUsesBinaryGUIDAndAccountControl(t *testing.T) {
	settings, _ := configSettings(loadConfig(t, "ldap:\n  directoryType: activeDirectory\n"), false)
	d := directory{settings}
	guid := []byte{0xae, 0x4f, 0x1d, 0xf8, 0xec, 0x7d, 0xd0, 0x11, 0xa7, 0x65, 0x00, 0xa0, 0xc9, 0x1e, 0x6b, 0xf6}
	entry := ldap.NewEntry("CN=Alice,"+testldap.Base, map[string][]string{"ObjectGUID": {string(guid)}, "userAccountControl": {"512"}, "sAMAccountName": {"alice"}})
	login, err := d.login(`CORP\alice`)
	if err != nil || login != "alice" {
		t.Fatalf("down-level logon: %q %v", login, err)
	}
	user, err := d.toUser(entry, login)
	if err != nil || user.id != testldap.UUID || user.username != "alice" {
		t.Fatalf("directory profile: %#v %v", user, err)
	}
	entry = ldap.NewEntry(entry.DN, map[string][]string{"ObjectGUID": {string(guid)}, "userAccountControl": {"514"}})
	_, err = d.toUser(entry, login)
	var failure *directoryFailure
	if !errors.As(err, &failure) || !failure.refused || failure.code != "USER_DISABLED" {
		t.Fatalf("disabled directory account: %v", err)
	}
}

func TestGroupMappingsRespectKnownNamingRules(t *testing.T) {
	settings := groupSettings{MatchByName: true, Mappings: []groupMapping{
		{Group: "CN=Reviewers,DC=example", PermissionSets: []string{"review"}},
		{Group: "caseExact=A,DC=example", PermissionSets: []string{"custom"}},
		{Group: "Reviewers", PermissionSets: []string{"by-name"}},
	}}
	groups := []string{"2.5.4.3=reviewers,0.9.2342.19200300.100.1.25=EXAMPLE", "caseExact=a,dc=example", "cn=Reviewers+uid=tag,dc=org", "cn=#0409526576696577657273,dc=example"}
	sets, ambiguous := mappedSets(settings, groups)
	if strings.Join(sets, ",") != "review,by-name" || ambiguous != "" {
		t.Fatalf("groups produce %v, ambiguous %q", sets, ambiguous)
	}
	_, ambiguous = mappedSets(settings, append(groups, "cn=Reviewers,dc=org"))
	if ambiguous != "Reviewers" {
		t.Fatal("ambiguous group name was accepted")
	}
}

func dbFixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	execFixture(t, db, `CREATE TABLE "user" (id TEXT PRIMARY KEY, name TEXT, email TEXT UNIQUE, email_verified BOOLEAN NOT NULL, image TEXT, username TEXT UNIQUE, created_at TEXT, updated_at TEXT, disabled_at TEXT, deleted_at TEXT, deleted_by TEXT, kind TEXT NOT NULL, description TEXT);
	CREATE TABLE account (id TEXT PRIMARY KEY, account_id TEXT, provider_id TEXT, user_id TEXT, password TEXT, created_at TEXT, updated_at TEXT, UNIQUE(provider_id,account_id));
	CREATE TABLE session (id TEXT PRIMARY KEY, expires_at TEXT, token TEXT UNIQUE, created_at TEXT, updated_at TEXT, ip_address TEXT, user_agent TEXT, user_id TEXT);
	CREATE TABLE authorization_permission_sets (key TEXT PRIMARY KEY, title TEXT, grants TEXT);
	CREATE TABLE authorization_permission_set_assignments (id TEXT PRIMARY KEY, subject_type TEXT, subject_id TEXT, permission_set_key TEXT, created_at TEXT, updated_at TEXT, UNIQUE(subject_type,subject_id,permission_set_key));
	INSERT INTO authorization_permission_sets VALUES ('member','Member','[]'),('review','Review','[]'),('manual','Manual','[]'),('root','Root','[]');`)
	return db
}

func execFixture(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestSignInRouteCreatesOrdinarySessionAndSynchronizesAssignments(t *testing.T) {
	testSignInRoute(t, dbFixture(t))
}

func TestOracleLDAPSignIn(t *testing.T) {
	root := os.Getenv("NOCOBASE_TEST_ORACLE_EXTRAS_ROOT")
	if root == "" {
		t.Skip("requires an isolated stock Oracle fixture")
	}
	cfg, err := config.Load(config.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := database.NewManager(cfg.Database, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_id" IN (SELECT "id" FROM "user" WHERE "email" = 'alice@example.test')`,
			`DELETE FROM "session" WHERE "user_id" IN (SELECT "id" FROM "user" WHERE "email" = 'alice@example.test')`,
			`DELETE FROM "account" WHERE "provider_id" = 'ldap' AND "account_id" = '` + testldap.UUID + `'`,
			`DELETE FROM "user" WHERE "email" = 'alice@example.test'`,
			`DELETE FROM "authorization_permission_sets" WHERE "id" IN ('oracle-ldap-review','oracle-ldap-manual')`,
		} {
			if _, err := db.ExecContext(context.Background(), query); err != nil {
				t.Error(err)
			}
		}
	})
	for _, key := range []string{"review", "manual"} {
		execFixture(t, db, `INSERT INTO "authorization_permission_sets" ("id", "key", "title", "grants", "created_at", "updated_at") VALUES (?,?,?,'[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, "oracle-ldap-"+key, key, key)
	}
	testSignInRoute(t, db)
	testOracleLDAPManagement(t, db)
}

func testOracleLDAPManagement(t *testing.T, db *sql.DB) {
	t.Helper()
	endpoint, ca := directoryFixture(t, false)
	cfg := loadConfig(t, directoryConfig(endpoint, ca, false)+"  groups:\n    mappings:\n      - group: "+testldap.Group+"\n        permissionSets: [review]\n")
	auth, err := authentication.New(db, authentication.Options{Secret: "fixture-signing-key-for-ldap-tests"})
	if err != nil {
		t.Fatal(err)
	}
	authz := authorization.New(db)
	if err := authz.Register(readSettings, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Config: cfg, Authz: authz, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		identity, err := auth.Required(r)
		if err != nil {
			return nil, err
		}
		return authz.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: identity.UserID})
	}}
	if err := RegisterWithAuth(mux, h, auth); err != nil {
		t.Fatal(err)
	}
	var root string
	if err := db.QueryRowContext(t.Context(), `SELECT "subject_id" FROM "authorization_permission_set_assignments" WHERE "subject_type"='user' AND "permission_set_key"='root' FETCH FIRST 1 ROW ONLY`).Scan(&root); err != nil {
		t.Fatal(err)
	}
	session := httptest.NewRecorder()
	if _, err := auth.FinishExternalSignIn(session, httptest.NewRequest("POST", "/", nil), root, true); err != nil {
		t.Fatal(err)
	}
	check := httptest.NewRequest("GET", "/", nil)
	for _, cookie := range session.Result().Cookies() {
		check.AddCookie(cookie)
	}
	identity, err := auth.Required(check)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM "session" WHERE "id"=?`, identity.SessionID); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct{ method, path, body, want string }{
		{"GET", "/api/authLdap/settings", "", `"title":"review"`},
		{"POST", "/api/authLdap/connection/test", `{"username":"alice"}`, `"ok":true`},
	} {
		r := httptest.NewRequest(tc.method, "http://app.example.test"+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Origin", "http://app.example.test")
		for _, cookie := range session.Result().Cookies() {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), testldap.BindPassword) {
			t.Fatalf("%s %s: HTTP %d", tc.method, tc.path, w.Code)
		}
	}
}

func TestMySQLSignInAndProvisioningRollback(t *testing.T) {
	db := testmysql.Open(t)
	t.Cleanup(func() {
		ctx := context.Background()
		for _, query := range []string{
			`DELETE FROM authorization_permission_set_assignments WHERE subject_id IN (SELECT id FROM "user" WHERE email IN ('alice@example.test', 'ldap-sync@example.test', 'ldap-conflict@example.test', 'ldap-rollback@example.test'))`,
			`DELETE FROM session WHERE user_id IN (SELECT id FROM "user" WHERE email IN ('alice@example.test', 'ldap-sync@example.test', 'ldap-conflict@example.test'))`,
			`DELETE FROM account WHERE provider_id = 'ldap' AND account_id IN ('` + testldap.UUID + `', 'ldap-rollback')`,
			`DELETE FROM "user" WHERE email IN ('alice@example.test', 'ldap-sync@example.test', 'ldap-conflict@example.test', 'ldap-rollback@example.test')`,
			`DELETE FROM authorization_permission_sets WHERE id IN ('ldap-member', 'ldap-review', 'ldap-manual', 'ldap-root')`,
		} {
			if _, err := db.ExecContext(ctx, query); err != nil {
				t.Error(err)
			}
		}
	})
	for _, key := range []string{"member", "review", "manual", "root"} {
		execFixture(t, db, `INSERT INTO authorization_permission_sets (id, "key", title, grants, created_at, updated_at)
			VALUES (?, ?, ?, '[]', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, "ldap-"+key, key, key)
	}
	testSignInRoute(t, db)

	ctx := t.Context()
	settings, _ := configSettings(loadConfig(t, "ldap:\n  users:\n    syncEmail: true\n"), false)
	authz := authorization.New(db)
	person := directoryUser{id: testldap.UUID, login: "alice", username: "alice", email: "ldap-sync@example.test"}
	id, err := resolveAccount(ctx, db, settings, person, authz)
	if err != nil {
		t.Fatal(err)
	}
	execFixture(t, db, `INSERT INTO "user" (id,name,email,kind,created_at,updated_at)
		VALUES ('ldap-conflict','Conflict','ldap-conflict@example.test','person',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	for _, next := range []string{"ldap-sync@example.test", "ldap-conflict@example.test"} {
		person.email = next
		if linked, err := resolveAccount(ctx, db, settings, person, authz); err != nil || linked != id {
			t.Fatalf("sync account: %q, %v", linked, err)
		}
		var email string
		if err := db.QueryRowContext(ctx, `SELECT email FROM "user" WHERE id = ?`, id).Scan(&email); err != nil || email != "ldap-sync@example.test" {
			t.Fatalf("synchronized email: %q, %v", email, err)
		}
	}

	settings.Users.DefaultPermissionSets = []string{"z-ldap-absent"}
	failed := directoryUser{id: "ldap-rollback", login: "rollback", username: "rollback", email: "ldap-rollback@example.test"}
	if _, err := resolveAccount(ctx, db, settings, failed, authz); !errors.Is(err, signInRefused) {
		t.Fatalf("provisioning with missing permission set: %v", err)
	}
	var partial int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM "user" WHERE email = ?) +
		(SELECT COUNT(*) FROM account WHERE provider_id = 'ldap' AND account_id = ?)`, failed.email, failed.id).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("rolled back provisioning left %d rows: %v", partial, err)
	}
	settings.Users.DefaultPermissionSets = nil
	type outcome struct {
		id  string
		err error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			id, err := resolveAccount(ctx, db, settings, failed, authz)
			results <- outcome{id, err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.id == "" || first.id != second.id {
		t.Fatalf("concurrent LDAP provisioning: %+v, %+v", first, second)
	}
}

func TestPostgresSharedLDAPSignIn(t *testing.T) {
	path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
	if path == "" {
		t.Skip("requires isolated Redis socket")
	}
	db := testpg.Open(t)
	for _, key := range []string{"root", "member", "review", "manual"} {
		execFixture(t, db, `INSERT INTO authorization_permission_sets(id,"key",title,grants,created_at,updated_at) VALUES (?,?,?,'[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP) ON CONFLICT ("key") DO NOTHING`, "ldap-"+key, key, key)
	}
	cache, err := caching.New(map[string]any{"default": "remote", "providers": map[string]any{"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}}}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cache.Close() })
	testLDAPSession(t, db, cache)
}

func testSignInRoute(t *testing.T, db *sql.DB) {
	t.Helper()
	testLDAPSession(t, db, nil)
}

func testLDAPSession(t *testing.T, db *sql.DB, cache *caching.Service) {
	t.Helper()
	endpoint, ca := directoryFixture(t, false)
	cfg := loadConfig(t, directoryConfig(endpoint, ca, false)+"  groups:\n    mappings:\n      - group: "+testldap.Group+"\n        permissionSets: [review]\nauth:\n  secret: fixture-signing-key-for-ldap-tests\n  plugins:\n    - id: ldap\n  emailAndPassword:\n    enabled: false\n    requireEmailVerification: true\n")
	if cache != nil {
		execFixture(t, db, `INSERT INTO config_entries(path,value,updated_at) VALUES ('auth.session.storeSessionInDatabase','false',CURRENT_TIMESTAMP)`)
	}
	options, err := authentication.FromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	options.Caching = cache
	auth, err := authentication.New(db, options)
	if err != nil {
		t.Fatal(err)
	}
	authz := authorization.New(db)
	mux := http.NewServeMux()
	auth.Register(mux)
	if err := Register(mux, &host.Host{DB: db, Config: cfg, Authz: authz}, auth); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/auth/sign-in/ldap", strings.NewReader(`{"username":"alice","password":"`+testldap.UserPassword+`","rememberMe":false}`))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("sign-in failed: HTTP %d %s", response.Code, response.Body.String())
	}
	var body struct {
		User  struct{ ID, Username, Email string }
		Token *string
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.User.Username != "alice" || body.User.Email != "alice@example.test" || body.Token != nil {
		t.Fatalf("invalid public sign-in response %v", err)
	}
	cookies := response.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("missing session cookies")
	}
	getSession := httptest.NewRequest(http.MethodGet, "/api/auth/get-session", nil)
	for _, cookie := range cookies {
		getSession.AddCookie(cookie)
	}
	identity, err := auth.Required(getSession)
	if err != nil || identity.UserID != body.User.ID {
		t.Fatalf("LDAP cookie cannot authenticate ordinary API requests: %v", err)
	}
	if cache != nil {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM "session" WHERE user_id=?`, identity.UserID).Scan(&count); err != nil || count != 0 {
			t.Fatal("LDAP persisted a cache-only session", err)
		}
	}
	var storedID, provider string
	if err := db.QueryRow(`SELECT "account_id","provider_id" FROM "account" WHERE "user_id" = ?`, identity.UserID).Scan(&storedID, &provider); err != nil || storedID != testldap.UUID || provider != "ldap" {
		t.Fatalf("account link: %s %s %v", storedID, provider, err)
	}
	var mapped bool
	if err := db.QueryRow(`SELECT COUNT(*) FROM "authorization_permission_set_assignments" WHERE "subject_id" = ? AND "permission_set_key" = 'review'`, identity.UserID).Scan(&mapped); err != nil || !mapped {
		t.Fatalf("LDAP group assignment = %t %v", mapped, err)
	}
	settings, _ := configSettings(cfg, false)
	execFixture(t, db, `INSERT INTO "authorization_permission_set_assignments" ("id","subject_type","subject_id","permission_set_key","created_at","updated_at")
		VALUES ('manual-id','user',?,'manual',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, identity.UserID)
	resolved, err := resolveAccount(context.Background(), db, settings, directoryUser{id: testldap.UUID, username: "alice", name: "Updated Alice"}, authz)
	if err != nil || resolved != identity.UserID {
		t.Fatalf("sign-in with stable identifier = %s %v", resolved, err)
	}
	for key, want := range map[string]int{"review": 0, "manual": 1} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM "authorization_permission_set_assignments" WHERE "subject_id" = ? AND "permission_set_key" = ?`, resolved, key).Scan(&count); err != nil || count != want {
			t.Fatalf("%s assignment count = %d, want %d: %v", key, count, want, err)
		}
	}
}

func TestLDAPEndpointFollowsDeploymentOnStartup(t *testing.T) {
	db := dbFixture(t)
	auth, err := authentication.New(db, authentication.Options{Secret: "fixture-signing-key-for-ldap-tests"})
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "auth:\n  plugins:\n    - id: ldap\n"
	const enabled = "ldap:\n  enabled: true\n  url: ldaps://directory.example.test\n  userSearch:\n    base: dc=example,dc=test\n"
	for _, tc := range []struct {
		name, section string
		clientEntry   bool
		route         bool
		startupError  string
	}{
		{name: "stock"},
		{name: "configured but disabled", section: declaration, route: true},
		{name: "disabled auth path", section: declaration + "  disabledPaths: [/sign-in/ldap]\n"},
		{name: "enabled with disabled auth path", section: declaration + "  disabledPaths: [/sign-in/ldap]\n" + enabled, startupError: "no LDAP endpoint is served"},
		{name: "enabled without native plugin", section: enabled, startupError: "no LDAP endpoint is served"},
		{name: "enabled", section: declaration + enabled, clientEntry: true, route: true},
		{name: "duplicate endpoint", section: declaration + "    - id: ldap\n", startupError: "must be installed once"},
		{name: "invalid endpoint declaration", section: declaration + "      enabled: true\n", startupError: "entry containing only id: ldap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadConfig(t, tc.section+"app: {}\n")
			mux := http.NewServeMux()
			err := Register(mux, &host.Host{DB: db, Config: cfg}, auth)
			if tc.startupError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.startupError) {
					t.Fatalf("startup error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, pattern := mux.Handler(httptest.NewRequest("POST", "/api/auth/sign-in/ldap", nil))
			if (pattern != "") != tc.route {
				t.Fatalf("LDAP sign-in pattern = %q", pattern)
			}
			entry, err := SignInMethod(context.Background(), db, cfg, "en-US")
			if (entry != nil) != tc.clientEntry || err != nil {
				t.Fatalf("LDAP client entry = %v, %v", entry, err)
			}
		})
	}
}

func TestLDAPSettingsAndConnectionUseSeparatePermissions(t *testing.T) {
	t.Run("memory", func(t *testing.T) { checkLDAPSettingsAndConnectionPermissions(t, nil) })
	t.Run("redis", func(t *testing.T) {
		path := os.Getenv("NOCOBASE_TEST_CACHE_REDIS_SOCKET")
		if path == "" {
			t.Skip("requires an isolated Redis Unix socket")
		}
		cache, err := caching.New(map[string]any{"default": "remote", "providers": map[string]any{
			"remote": map[string]any{"driver": "redis", "connection": map[string]any{"path": path}},
		}}, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cache.Close() })
		checkLDAPSettingsAndConnectionPermissions(t, cache)
	})
}

func checkLDAPSettingsAndConnectionPermissions(t *testing.T, cache *caching.Service) {
	endpoint, ca := directoryFixture(t, false)
	cfg := loadConfig(t, directoryConfig(endpoint, ca, false))
	db := dbFixture(t)
	execFixture(t, db, `INSERT INTO "user" (id,name,email,email_verified,created_at,updated_at,kind) VALUES
		('reader','Reader','reader@example.test',FALSE,'2026-01-01T00:00:00.000','2026-01-01T00:00:00.000','person'),
		('admin','Admin','admin@example.test',FALSE,'2026-01-01T00:00:00.000','2026-01-01T00:00:00.000','person');
		INSERT INTO authorization_permission_sets VALUES ('read-ldap','Read LDAP','[{"resource":{"type":"resource","id":"authentication.settings"},"actions":[{"action":"read"}]}]');
		INSERT INTO authorization_permission_set_assignments VALUES ('read-only','user','reader','read-ldap','now','now'),('admin-root','user','admin','root','now','now');`)
	auth, err := authentication.New(db, authentication.Options{Secret: "fixture-signing-key-for-ldap-tests", Caching: cache})
	if err != nil {
		t.Fatal(err)
	}
	authz := authorization.New(db)
	if err := authz.Register(readSettings, authorization.ActionOptions{CredentialAllowed: true}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h := &host.Host{DB: db, Config: cfg, Authz: authz, Permissions: func(r *http.Request) (*authorization.Permissions, error) {
		identity, err := auth.Required(r)
		if err != nil {
			return nil, err
		}
		return authz.Resolve(r.Context(), authorization.Principal{Type: authorization.UserPrincipal, ID: identity.UserID})
	}}
	if err := RegisterWithAuth(mux, h, auth); err != nil {
		t.Fatal(err)
	}
	cookiesFor := func(id string) []*http.Cookie {
		t.Helper()
		w := httptest.NewRecorder()
		u, err := auth.FinishExternalSignIn(w, httptest.NewRequest("POST", "/", nil), id, true)
		if err != nil || u == nil {
			t.Fatalf("fixture session for %s: %v", id, err)
		}
		return w.Result().Cookies()
	}
	call := func(method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://app.example.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://app.example.test")
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := call("GET", "/api/authLdap/settings", ""); w.Code != 401 {
		t.Fatalf("anonymous settings: %d", w.Code)
	}
	reader := cookiesFor("reader")
	if w := call("GET", "/api/authLdap/settings", "", reader...); w.Code != 200 || strings.Contains(w.Body.String(), testldap.BindPassword) || strings.Contains(w.Body.String(), ca) || !strings.Contains(w.Body.String(), `"bindPasswordConfigured":true`) {
		t.Fatalf("settings access or redaction failed: %d", w.Code)
	}
	const path = "/api/authLdap/connection/test"
	if w := call("POST", path, `{"username":"alice"}`, reader...); w.Code != 403 {
		t.Fatalf("read-only connection test: %d", w.Code)
	}
	admin := cookiesFor("admin")
	for range 6 {
		w := call("POST", path, `{"username":"alice"}`, admin...)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) || strings.Contains(w.Body.String(), testldap.BindPassword) {
			var response struct {
				Error struct {
					Reason string `json:"reason"`
				} `json:"error"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &response)
			t.Fatalf("connection test failed or leaked credentials: %d %s", w.Code, response.Error.Reason)
		}
	}
	if w := call("POST", path, `{}`, admin...); w.Code != 429 || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("connection test limit: %d", w.Code)
	}
	if cache != nil {
		counter, err := cache.GetCounter("auth-ldap-connection-tests", "")
		if err != nil {
			t.Fatal(err)
		}
		if count, err := counter.Get(t.Context(), "admin"); err != nil || count != 7 {
			t.Fatalf("LDAP probe count = %d, %v", count, err)
		}
		if count, err := counter.Get(t.Context(), "reader"); err != nil || count != 0 {
			t.Fatalf("unauthorized LDAP probe count = %d, %v", count, err)
		}
	}
}

func TestProvisioningRefusesMissingMappedSetAndAmbiguousAccounts(t *testing.T) {
	db := dbFixture(t)
	cfg := loadConfig(t, "ldap:\n  users:\n    linkExistingBy: [username, email]\n  groups:\n    mappings:\n      - group: "+testldap.Group+"\n        permissionSets: [absent]\n")
	settings, issues := configSettings(cfg, false)
	if invalid := firstError(issues); invalid != nil {
		t.Fatal(invalid)
	}
	u := directoryUser{id: testldap.UUID, login: "alice", username: "alice", email: "alice@example.test", groups: []string{testldap.Group}}
	_, err := resolveAccount(context.Background(), db, settings, u, authorization.New(db))
	if !errors.Is(err, signInRefused) {
		t.Fatalf("missing set = %v", err)
	}
	var rows int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM "user") + (SELECT COUNT(*) FROM account)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("partial provisioning: %d %v", rows, err)
	}
	execFixture(t, db, `INSERT INTO "user" (id,name,email,email_verified,username,kind) VALUES ('by-name','Name','name@example.test',FALSE,'alice','person'),('by-email','Email','alice@example.test',FALSE,'different','person')`)
	_, err = resolveAccount(context.Background(), db, settings, u, authorization.New(db))
	if !errors.Is(err, accountConflict) {
		t.Fatalf("mismatched local accounts = %v", err)
	}
}

func TestLastActiveRootCannotBeRemovedByLDAP(t *testing.T) {
	db := dbFixture(t)
	settings, _ := configSettings(loadConfig(t, "ldap:\n  groups:\n    mappings:\n      - group: "+testldap.Group+"\n        permissionSets: [root]\n"), false)
	user := directoryUser{id: testldap.UUID, username: "alice", login: "alice", groups: []string{testldap.Group}}
	id, err := resolveAccount(t.Context(), db, settings, user, authorization.New(db))
	if err != nil {
		t.Fatal(err)
	}
	user.groups = nil
	_, err = resolveAccount(t.Context(), db, settings, user, authorization.New(db))
	if !errors.Is(err, signInRefused) {
		t.Fatalf("expected last protected assignment to refuse sign-in, got %v", err)
	}
	var assigned string
	if err := db.QueryRow(`SELECT subject_id FROM authorization_permission_set_assignments WHERE permission_set_key = 'root'`).Scan(&assigned); err != nil || assigned != id {
		t.Fatalf("protected assignment: %q %v", assigned, err)
	}
}

func TestPostgresConcurrentLDAPProvisioning(t *testing.T) {
	dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
	if dsn == "" {
		t.Skip("STOCKPG_TEST_ADMIN_DSN is unset")
	}
	pg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test settings")
	}
	admin := stdlib.OpenDB(*pg)
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	name := "ldap_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE nocobase_reference`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	manager, err := database.NewManager(config.Database{Dialect: "postgres", Host: pg.Host, Port: int(pg.Port), Username: pg.User, Password: pg.Password, Database: name}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := configSettings(loadConfig(t, "ldap:\n  groups:\n    mappings:\n      - group: "+testldap.Group+"\n        permissionSets: [root]\n"), false)
	type outcome struct {
		id  string
		err error
	}
	results := make(chan outcome, 2)
	authz := authorization.New(db)
	user := directoryUser{id: testldap.UUID, login: "ldap-pg-alice", username: "ldap-pg-alice", email: "ldap-pg-fixture@example.test", groups: []string{testldap.Group}}
	for range 2 {
		go func() { id, err := resolveAccount(ctx, db, settings, user, authz); results <- outcome{id, err} }()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.id == "" || first.id != second.id {
		t.Fatalf("concurrent provisioning = %v, %v", first, second)
	}
	user.groups = nil
	id, err := resolveAccount(ctx, db, settings, user, authz)
	if err != nil || id != first.id {
		t.Fatalf("existing account = %s %v", id, err)
	}
	var links, managed int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM account WHERE user_id = ? AND provider_id = 'ldap'),
		(SELECT COUNT(*) FROM authorization_permission_set_assignments WHERE subject_id = ? AND permission_set_key = 'root')`, id, id).Scan(&links, &managed); err != nil || links != 1 || managed != 0 {
		t.Fatalf("links=%d managed=%d err=%v", links, managed, err)
	}
}

func TestConfigurationRejectsCredentialExposure(t *testing.T) {
	for _, input := range []struct{ config, code string }{
		{"  url: ldap://127.0.0.1\n  allowInsecureTransport: true\n", "URL_INSECURE"},
		{"  url: ldaps://127.0.0.1\n  allowInsecureTransport: true\n  tls:\n    rejectUnauthorized: false\n", "CERTIFICATE_UNCHECKED"},
		{"  url: ldaps://user:synthetic-password@127.0.0.1\n", "URL_INVALID"},
	} {
		cfg := loadConfig(t, "ldap:\n  enabled: true\n  userSearch:\n    base: "+testldap.Base+"\n"+input.config)
		s, issues := configSettings(cfg, false)
		invalid := firstError(issues)
		if invalid == nil || invalid.Code != input.code {
			t.Fatalf("expected %s, got %v", input.code, invalid)
		}
		encoded, _ := json.Marshal(issues)
		if strings.Contains(string(encoded)+strings.Join(s.urls, ","), "synthetic-password") {
			t.Fatal("credential leaked through diagnostics")
		}
	}
}
