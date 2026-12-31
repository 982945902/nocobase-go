package inspector_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/accessrules"
	"nocobase.local/server/internal/authentication"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/caching"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/permissionsets"
)

func TestOracleStockACL(t *testing.T) {
	root := os.Getenv("NB_DATABASE_TEST_ORACLE_ACL_ROOT")
	passwordFile := os.Getenv("NB_DATABASE_TEST_ORACLE_ACL_PASSWORD_FILE")
	if root == "" || passwordFile == "" {
		t.Skip("requires an isolated provisioned Oracle stock schema and seeded administrator password file")
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil {
		t.Fatal("read seeded administrator password file")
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
	ctx := t.Context()
	db, err := manager.Open(ctx, "")
	if err != nil || !database.IsOracle(db) {
		t.Fatal("open isolated Oracle database")
	}
	cache, err := caching.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://localhost:13000"
	auth, err := authentication.New(db, authentication.Options{Secret: uuid.NewString() + uuid.NewString(), PublicOrigin: origin, Caching: cache})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	auth.Register(mux)
	login := func(path, body string) (*http.Cookie, string) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/auth/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s returned %d", path, w.Code)
		}
		for _, cookie := range w.Result().Cookies() {
			if cookie.Name != auth.SessionCookieName() {
				continue
			}
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(cookie)
			identity, err := auth.Required(r)
			if err != nil {
				t.Fatalf("resolve %s fixture session: %v", path, err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM "session" WHERE "id" = ?`, identity.SessionID); err != nil {
					t.Error(err)
				}
			})
			return cookie, identity.UserID
		}
		t.Fatalf("%s returned no session cookie", path)
		return nil, ""
	}
	adminCookie, adminID := login("sign-in/username", fmt.Sprintf(`{"username":"parityroot","password":%q}`, strings.TrimSpace(string(password))))
	key := "acl-" + uuid.NewString()[:8]
	memberCookie, memberID := login("sign-up/email", fmt.Sprintf(`{"name":%q,"email":%q,"password":%q}`, key, key+"@example.test", uuid.NewString()))
	acl := authorization.New(db)
	t.Cleanup(func() {
		for _, cleanup := range []struct{ query, value string }{
			{`DELETE FROM "authorization_sharing_rule_assignments" WHERE "subject_id" = ?`, memberID},
			{`DELETE FROM "authorization_sharing_rules" WHERE "key" = ?`, key},
			{`DELETE FROM "authorization_restriction_rule_assignments" WHERE "subject_id" = ?`, memberID},
			{`DELETE FROM "authorization_restriction_rules" WHERE "key" = ?`, key},
			{`DELETE FROM "authorization_default_access_rules" WHERE "key" = ?`, key},
			{`DELETE FROM "authorization_permission_set_assignments" WHERE "subject_id" = ?`, memberID},
			{`DELETE FROM "authorization_permission_sets" WHERE "key" = ?`, key},
			{`DELETE FROM "session" WHERE "user_id" = ?`, memberID},
			{`DELETE FROM "account" WHERE "user_id" = ?`, memberID},
			{`DELETE FROM "user" WHERE "id" = ?`, memberID},
		} {
			if _, err := db.ExecContext(context.Background(), cleanup.query, cleanup.value); err != nil {
				t.Error(err)
			}
		}
	})
	admin, err := acl.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: adminID})
	if err != nil || !admin.IsUnrestricted() || !slices.Contains(admin.PermissionSets(), "root") {
		t.Fatalf("resolve stock administrator: %v", err)
	}
	view := authorization.ActionAccess("users", "view")
	actor := func(r *http.Request) (authorization.Principal, error) {
		identity, err := auth.Required(r)
		if err != nil {
			return authorization.Principal{}, err
		}
		return authorization.Principal{Type: authorization.UserPrincipal, ID: identity.UserID}, nil
	}
	resolve := func(r *http.Request) (*authorization.Permissions, error) {
		principal, err := actor(r)
		if err != nil {
			return nil, err
		}
		if principal.ID == memberID {
			return acl.ResolveCredential(r.Context(), principal, authorization.CredentialScope{
				Allows: func(check authorization.Check) bool { return check == view },
				Records: func(authorization.Check, string) (authorization.RecordLimit, error) {
					return authorization.RecordLimit{IDs: []string{memberID}}, nil
				},
			})
		}
		return acl.Resolve(r.Context(), principal)
	}
	for _, register := range []func() error{
		func() error { return permissionsets.RegisterWithResolver(mux, db, actor, acl, cfg, resolve) },
		func() error { return accessrules.Register(mux, db, actor, resolve, acl, cfg) },
		func() error { return inspector.Register(mux, db, actor, resolve, acl, cfg) },
	} {
		if err := register(); err != nil {
			t.Fatal(err)
		}
	}
	operationKey := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	call := func(method, path, credential, body, receipt string, status int, expected ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/authorization/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if credential == "restricted" {
			r.AddCookie(memberCookie)
		} else {
			r.AddCookie(adminCookie)
		}
		if receipt != "" {
			r.Header.Set("Idempotency-Key", receipt)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body)
		}
		for _, value := range expected {
			if !strings.Contains(w.Body.String(), value) {
				t.Fatalf("%s %s did not contain %q: %s", method, path, value, w.Body)
			}
		}
		return w
	}
	set := "permissionSets/" + key
	call("GET", "permissionSets/root", "", "", "", 200, `"unrestricted":true`)
	call("GET", "inspector/options", "", "", "", 200, `"subjectTypes"`)
	call("GET", "inspector/subjects/user?q="+key+"&pageSize=1", "", "", "", 200, memberID, `"total":1`)
	call("POST", "inspector/subjects/user/resolve", "", fmt.Sprintf(`{"ids":[%q]}`, memberID), "", 200, memberID)
	call("GET", "inspector/health", "restricted", "", "", 403)
	filter := fmt.Sprintf(`{"type":"recordAccess","key":"customFilter","params":{"filter":{"kind":"condition","path":["name"],"operator":"$eq","value":%q}}}`, key)
	data := fmt.Sprintf(`{"key":%q,"title":"Oracle ACL","grants":[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":"users.self"}}},{"action":"edit","policy":{"type":"composite","scopes":{"user":%s}}}]}]}`, key, filter)
	receipt := operationKey()
	created := call("POST", "permissionSets", "", data, receipt, 201, key)
	replay := call("POST", "permissionSets", "", data, receipt, 201, key)
	if replay.Header().Get("Idempotency-Replayed") != "true" || replay.Body.String() != created.Body.String() {
		t.Fatal("permission set create did not replay the committed receipt")
	}
	call("POST", "permissionSets", "", data, operationKey(), 409)
	call("PATCH", set, "", `{"title":"Oracle ACL updated"}`, operationKey(), 200, "Oracle ACL updated")
	assignment := fmt.Sprintf(`{"id":%q,"subject":{"type":"user","id":%q}}`, key, memberID)
	call("POST", set+"/assignments", "", assignment, "", 201)
	call("POST", set+"/assignments", "", assignment, "", 409)
	call("GET", set+"/assignments", "", "", "", 200, memberID)
	call("GET", "permissionSets?subjectType=user&subjectId="+memberID, "", "", "", 200, key)
	call("GET", "inspector/configuredAccess?subjectType=user&subjectId="+memberID, "", "", "", 200, key, memberID)
	call("GET", "permissionSets", "restricted", "", "", 403)
	call("POST", "permissionSets", "restricted", data, operationKey(), 403)
	rule := fmt.Sprintf(`{"key":%q,"resource":{"type":"resource","id":"users"},"subjects":[{"type":"user","id":%q}],"actions":[{"action":"view","scopeKey":"user","selection":{"type":"records","ids":[%q]}}]}`, key, memberID, adminID)
	call("POST", "sharingRules", "", rule, operationKey(), 201, key)
	call("GET", "sharingRules", "", "", "", 200, key)
	call("PATCH", "sharingRules/"+key, "", fmt.Sprintf(`{"title":"Oracle share","subjects":[{"type":"user","id":%q}]}`, memberID), operationKey(), 200, "Oracle share")
	inspect := fmt.Sprintf(`{"subject":{"type":"user","id":%q},"resource":{"type":"resource","id":"users"},"action":"view","scope":"user","ids":[%q,%q]}`, memberID, adminID, memberID)
	result := call("POST", "inspector/records", "", inspect, "", 200)
	var inspected struct {
		Data struct {
			Reached []string `json:"reached"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &inspected); err != nil {
		t.Fatal(err)
	}
	if reached := inspected.Data.Reached; len(reached) != 2 || !slices.Contains(reached, adminID) || !slices.Contains(reached, memberID) {
		t.Fatalf("expected self and shared records, got %v", reached)
	}
	defaultRule := fmt.Sprintf(`{"key":%q,"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","scopeKey":"user","selection":{"type":"all"}}]}`, key)
	call("POST", "defaultAccess", "", defaultRule, operationKey(), 201, key)
	call("GET", "permissionSets/options", "", "", "", 200, `"wideDefault":true`)
	call("POST", "defaultAccess", "", strings.Replace(defaultRule, key, key+"-conflict", 1), operationKey(), 409, "DEFAULT_ACCESS_CONFLICT")
	call("DELETE", "defaultAccess/"+key, "", "", operationKey(), 204)

	restriction := fmt.Sprintf(`{"key":%q,"resource":{"type":"database.collection","id":"user"},"subjects":[{"type":"user","id":%q}],"actions":[{"action":"read","selection":%s}]}`, key, memberID, filter)
	call("POST", "restrictionRules", "", restriction, operationKey(), 201, key)
	call("POST", "inspector/records", "", inspect, "", 200, fmt.Sprintf(`"reached":[%q]`, memberID))
	decision := fmt.Sprintf(`{"subject":{"type":"user","id":%q},"resource":{"type":"resource","id":"users"},"action":"view"}`, memberID)
	call("POST", "inspector/decide", "", decision, "", 200, `"effect":"conditional"`, `"sharing-rules"`, `"restriction-rules"`)
	call("DELETE", "restrictionRules/"+key, "", "", operationKey(), 204)

	credentialRequest := httptest.NewRequest("GET", "/", nil)
	credentialRequest.AddCookie(memberCookie)
	limited, err := resolve(credentialRequest)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := limited.Policy(ctx, view)
	if err != nil || limited.IsUnrestricted() || !slices.Contains(limited.PermissionSets(), key) || !policy.Allows(memberID) || policy.Allows(adminID) {
		t.Fatalf("scoped credential grant or record boundaries failed: %+v, %v", policy, err)
	}
	edit := authorization.ActionAccess("users", "edit")
	member, err := acl.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: memberID})
	if err != nil {
		t.Fatal(err)
	}
	if member.Authorize(ctx, edit).Effect == authorization.Deny || limited.Authorize(ctx, edit).Effect != authorization.Deny {
		t.Fatal("credential scope did not deny a granted action outside its scope")
	}
	call("DELETE", "sharingRules/"+key, "", "", operationKey(), 204)
	call("DELETE", set+"/assignments/"+key, "", "", "", 204)
	call("DELETE", set, "", "", operationKey(), 204)
	call("GET", set, "", "", "", 404)
}
