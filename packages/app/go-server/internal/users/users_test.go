package users

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/authorization"
)

func testAPI(t *testing.T) (*sql.DB, http.Handler) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "users.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE user (id TEXT PRIMARY KEY,name TEXT,username TEXT UNIQUE,email TEXT UNIQUE,email_verified BOOLEAN,disabled_at TEXT,
		 last_disabled_at TEXT,deleted_at TEXT,kind TEXT,description TEXT,created_at TEXT,updated_at TEXT);
		CREATE TABLE account (id TEXT PRIMARY KEY,account_id TEXT,provider_id TEXT,user_id TEXT,password TEXT,created_at TEXT,updated_at TEXT);
		CREATE TABLE session (user_id TEXT);
		CREATE TABLE verification (value TEXT);
		CREATE TABLE authorization_permission_sets (key TEXT PRIMARY KEY,title TEXT,grants TEXT);
		CREATE TABLE api_key_prefix_exemptions (permission_set_key TEXT PRIMARY KEY);
		CREATE TABLE authorization_default_access_rules (resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_sharing_rule_assignments (sharing_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		CREATE TABLE authorization_restriction_rules (id TEXT PRIMARY KEY, resource_type TEXT, resource_id TEXT, actions JSON);
		CREATE TABLE authorization_restriction_rule_assignments (restriction_rule_id TEXT, subject_type TEXT, subject_id TEXT);
		CREATE TABLE authorization_permission_set_assignments (id TEXT PRIMARY KEY,subject_type TEXT,subject_id TEXT,permission_set_key TEXT,
		 created_at TEXT,updated_at TEXT);
		CREATE TABLE mutation_receipts (id TEXT PRIMARY KEY,digest TEXT,result TEXT,expires_at TEXT);
		CREATE TABLE user_invitations (id TEXT PRIMARY KEY,email TEXT,token_hash TEXT UNIQUE,role_scopes TEXT,data TEXT,summary TEXT,status TEXT,
		 invited_by_id TEXT,expires_at TEXT,sent_at TEXT,send_error TEXT,accepted_user_id TEXT,accepted_at TEXT,created_at TEXT,updated_at TEXT,locale TEXT);
		CREATE TABLE user_preferences (id TEXT PRIMARY KEY,user_id TEXT,key TEXT,value TEXT,created_at TEXT,updated_at TEXT,UNIQUE(user_id,key));
		INSERT INTO user VALUES ('admin','Admin',NULL,'admin@example.com',1,NULL,NULL,NULL,'person',NULL,'2026-01-01T00:00:00.000','2026-01-01T00:00:00.000');
		INSERT INTO authorization_permission_sets VALUES ('root','Root','[]'), ('member','Member','[]');
		INSERT INTO authorization_permission_set_assignments VALUES ('user:admin:root','user','admin','root','','');
	`)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := Register(mux, db, func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("Test-Actor")}, nil
	}, authorization.New(db)); err != nil {
		t.Fatal(err)
	}
	return db, mux
}

func call(h http.Handler, method, path, actor, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://example.com"+path, strings.NewReader(body))
	r.Header.Set("Test-Actor", actor)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireResponse(t *testing.T, w *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), reason) {
		t.Fatalf("expected status %d and %q, got %d with %s", status, reason, w.Code, w.Body.String())
	}
}

func operationKey() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }

func TestUserAdministration(t *testing.T) {
	db, app := testAPI(t)
	payload := `{"name":"Somebody","email":" NEW@Example.com ","username":" new.user ","password":"test-password"}`
	key := operationKey()
	requireResponse(t, call(app, "POST", "/api/users", "admin", "", payload), 400, "OPERATION_KEY_REQUIRED")
	created := call(app, "POST", "/api/users", "admin", key, payload)
	requireResponse(t, created, 201, `"app":["member"]`)
	var response struct{ Data managedUser }
	if err := json.Unmarshal(created.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	user := response.Data
	if user.Username == nil || *user.Username != "new.user" || user.Email != "new@example.com" || user.EmailVerified {
		t.Fatalf("unexpected normalization: %+v", user)
	}
	replayed := call(app, "POST", "/api/users", "admin", key, payload)
	if replayed.Header().Get("Idempotency-Replayed") != "true" || created.Body.String() != replayed.Body.String() {
		t.Fatalf("receipt replay differs: %s", replayed.Body.String())
	}
	requireResponse(t, call(app, "POST", "/api/users", "admin", key, strings.Replace(payload, "Somebody", "Different", 1)), 409, "OPERATION_CONFLICT")
	path := "/api/users/" + user.ID
	requireResponse(t, call(app, "PATCH", path, "admin", operationKey(), `{"name":"Changed","roleScopes":{"app":["root"]}}`), 400, "PROTECTED_ROLE_ASSIGNMENT")
	requireResponse(t, call(app, "GET", path, "admin", "", ""), 200, "Somebody")
	requireResponse(t, call(app, "PATCH", path, "admin", operationKey(), `{"username":null,"roleScopes":{"app":[]}}`), 200, `"app":[]`)
	requireResponse(t, call(app, "GET", "/api/users?roleScope=app&role=member", "admin", "", ""), 200, `"total":0`)
	requireResponse(t, call(app, "POST", "/api/users/admin/disable", "admin", operationKey(), ""), 400, "LAST_ASSIGNMENT")
	if _, err := db.Exec(`INSERT INTO session VALUES (?); INSERT INTO verification VALUES (?)`, user.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	disabled := call(app, "POST", path+"/disable", "admin", operationKey(), "")
	requireResponse(t, disabled, 200, `"disabledAt":"`)
	var sessions, links int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM session), (SELECT count(*) FROM verification)`).Scan(&sessions, &links); err != nil || sessions != 0 || links != 0 {
		t.Fatalf("sessions=%d verification=%d error=%v", sessions, links, err)
	}
	requireResponse(t, call(app, "POST", path+"/enable", "admin", operationKey(), ""), 200, `"disabledAt":null`)
	var original, replacement string
	if err := db.QueryRow(`SELECT password FROM account WHERE user_id=? AND provider_id='credential'`, user.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	requireResponse(t, call(app, "POST", path+"/resetPassword", "admin", operationKey(), `{"password":"new-test-password"}`), 204, "")
	if err := db.QueryRow(`SELECT password FROM account WHERE user_id=? AND provider_id='credential'`, user.ID).Scan(&replacement); err != nil || original == replacement {
		t.Fatalf("reset did not replace the credential: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO session VALUES (?)`, user.ID); err != nil {
		t.Fatal(err)
	}
	requireResponse(t, call(app, "POST", path+"/revokeSessions", "admin", operationKey(), ""), 204, "")
	if err := db.QueryRow(`SELECT count(*) FROM session WHERE user_id=?`, user.ID).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("session revocation left %d sessions: %v", sessions, err)
	}
	requireResponse(t, call(app, "DELETE", path+"?confirm=true", "admin", operationKey(), ""), 400, "USER_DELETION_NOT_CONFIGURED")
}

func TestInvitationRotationAndAcceptance(t *testing.T) {
	db, app := testAPI(t)
	path := "/api/users/invitations"
	created := call(app, "POST", path, "admin", "", `{"emails":[" person@example.com ","PERSON@example.com","admin@example.com"],"locale":"ja-JP"}`)
	requireResponse(t, created, 201, `"outcome":"existingUser"`)
	var invitations struct{ Data []invitationResult }
	if err := json.Unmarshal(created.Body.Bytes(), &invitations); err != nil || len(invitations.Data) != 2 {
		t.Fatalf("invalid invite results %s: %v", created.Body, err)
	}
	first := invitations.Data[0]
	old := strings.TrimPrefix(first.InviteURL, "https://example.com/invite/")
	lookup := func(token string) *httptest.ResponseRecorder {
		return call(app, "POST", path+"/lookup", "", "", fmt.Sprintf(`{"token":%q}`, token))
	}
	requireResponse(t, lookup(old), 200, `"locale":"ja-JP"`)
	resend := call(app, "POST", path+"/"+first.InvitationID+"/resend?sendEmail=false", "admin", "", "")
	requireResponse(t, resend, 200, `"emailSent":false`)
	var rotated struct{ Data invitationResult }
	if err := json.Unmarshal(resend.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}
	next := strings.TrimPrefix(rotated.Data.InviteURL, "https://example.com/invite/")
	requireResponse(t, lookup(old), 400, "INVITATION_NOT_FOUND")
	accept := fmt.Sprintf(`{"token":%q,"name":"Invited","password":"test-password"}`, next)
	requireResponse(t, call(app, "POST", path+"/accept", "", "", accept), 200, `"existingAccount":false`)
	requireResponse(t, lookup(next), 400, "INVITATION_ACCEPTED")
	requireResponse(t, call(app, "GET", path, "admin", "", ""), 200, `"total":0`)
	var userID, hash string
	if err := db.QueryRow(`SELECT accepted_user_id, token_hash FROM user_invitations WHERE id=?`, first.InvitationID).Scan(&userID, &hash); err != nil || hash == next || hash != tokenHash(next) {
		t.Fatalf("invitation was not stored as a claimed hash: %v", err)
	}
	requireResponse(t, call(app, "GET", "/api/users/me/preferences", userID, "", ""), 200, `"i18n.locale":"ja-JP"`)
	requireResponse(t, call(app, "POST", "/api/users/scopes/resolve", "admin", "", `{"conditions":[{"type":"role","params":{"scope":"app","roles":["member"]}}]}`), 200, userID)
}

func TestExistingAccountMustAcceptItsOwnInvitation(t *testing.T) {
	_, app := testAPI(t)
	path := "/api/users/invitations"
	created := call(app, "POST", path, "admin", "", `{"emails":["same@example.com"],"roleScopes":{"app":[]}}`)
	requireResponse(t, created, 201, `"emailSent":false`)
	var invitations struct{ Data []invitationResult }
	if err := json.Unmarshal(created.Body.Bytes(), &invitations); err != nil || len(invitations.Data) != 1 {
		t.Fatalf("invitation response: %v", err)
	}
	token := strings.TrimPrefix(invitations.Data[0].InviteURL, "https://example.com/invite/")
	account := call(app, "POST", "/api/users", "admin", operationKey(), `{"name":"Existing Person","email":"same@example.com","password":"test-password"}`)
	requireResponse(t, account, 201, `"app":["member"]`)
	var user struct{ Data managedUser }
	if err := json.Unmarshal(account.Body.Bytes(), &user); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"token":%q,"name":"Ignored Name","password":""}`, token)
	requireResponse(t, call(app, "POST", path+"/accept", "admin", "", input), 400, "INVITATION_SIGN_IN_REQUIRED")
	requireResponse(t, call(app, "POST", path+"/accept", user.Data.ID, "", input), 200, `"existingAccount":true`)
	retained := call(app, "GET", "/api/users/"+user.Data.ID, "admin", "", "")
	requireResponse(t, retained, 200, `"name":"Existing Person"`)
	requireResponse(t, retained, 200, `"app":["member"]`)
}

func TestScopedDirectoryAndRoleChanges(t *testing.T) {
	db, app := testAPI(t)
	_, err := db.Exec(`
		INSERT INTO user (id, name, email, email_verified, kind, created_at, updated_at)
		VALUES ('viewer','Viewer','viewer@example.com',0,'person','2026-01-01T00:00:00.000Z','2026-01-01T00:00:00.000Z');
		INSERT INTO authorization_permission_sets VALUES ('scoped', '"Restricted editor"',
		 '[{"resource":{"type":"resource","id":"users"},"actions":[
		 {"action":"view","policy":{"type":"composite","scopes":{"user":"users.self"}}},
		 {"action":"edit","policy":{"type":"composite","scopes":{"user":"users.self"}}},
		 {"action":"assignRole","policy":{"type":"composite","scopes":{"user":"users.self"}}},
		 {"action":"invite"}]}]');
		INSERT INTO authorization_permission_sets VALUES ('system-key-private', '"Hidden"', '[]');
		INSERT INTO authorization_permission_set_assignments VALUES ('user:viewer:scoped','user','viewer','scoped','','');
	`)
	if err != nil {
		t.Fatal(err)
	}
	list := call(app, "GET", "/api/users", "viewer", "", "")
	requireResponse(t, list, 200, `"total":1`)
	if strings.Contains(list.Body.String(), "admin@example.com") {
		t.Fatal("list exposed an account outside the caller's scope")
	}
	requireResponse(t, call(app, "GET", "/api/users/admin", "viewer", "", ""), 404, "USER_NOT_FOUND")
	requireResponse(t, call(app, "PUT", "/api/users/viewer/roleScopes/app", "viewer", operationKey(), `{"value":["scoped"]}`), 403, "SELF_ROLE_CHANGE_DENIED")
	requireResponse(t, call(app, "POST", "/api/users/invitations", "viewer", "", `{"emails":["candidate@example.com"],"roleScopes":{"app":[]}}`), 403, "AUTHORIZATION_DENIED")
	options := call(app, "GET", "/api/users/options", "admin", "", "")
	requireResponse(t, options, 200, `"label":"Restricted editor"`)
	if strings.Contains(options.Body.String(), "system-key-private") {
		t.Fatal("user options advertised a protected API key role")
	}
}
