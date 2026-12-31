package department

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/users"
)

func TestOracleDirectory(t *testing.T) {
	root := os.Getenv("NOCOBASE_ORACLE_DIRECTORY_TEST_ROOT")
	if root == "" {
		t.Skip("set NOCOBASE_ORACLE_DIRECTORY_TEST_ROOT to a disposable, initialized Oracle app root")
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
		t.Fatal("app root did not open an Oracle database")
	}
	var admin string
	if err := db.QueryRowContext(ctx, `SELECT "id" FROM "user" WHERE "username"='parityroot'`).Scan(&admin); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	acl := authorization.New(db)
	principal := func(r *http.Request) (authorization.Principal, error) {
		return authorization.Principal{Type: authorization.UserPrincipal, ID: r.Header.Get("Test-Actor")}, nil
	}
	if err := Register(mux, db, principal, acl); err != nil {
		t.Fatal(err)
	}
	if err := users.Register(mux, db, principal, acl, users.Options{Departments: NewDirectory(db), Locales: []string{"ja-JP"}}); err != nil {
		t.Fatal(err)
	}
	f := fixture{t: t, db: db, handler: mux}
	key := func() string { return fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString()) }
	call := func(actor, method, path, operation string, body any) *httptest.ResponseRecorder {
		t.Helper()
		input, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(method, path, strings.NewReader(string(input)))
		r.Header.Set("Test-Actor", actor)
		r.Header.Set("Accept-Language", "ja-JP")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", operation)
		r.Header.Set("X-Request-Id", "oracle-directory-test")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	label := "Oracle Directory " + suffix
	identity := object{"name": label + " Member", "email": suffix + "@example.test", "username": "dir_" + suffix, "password": "fixture-password"}
	operation := key()
	first := call(admin, "POST", "/api/users", operation, identity)
	member := decodeResponse(t, first, 201)["data"].(object)["id"].(string)
	replay := call(admin, "POST", "/api/users", operation, identity)
	if replay.Header().Get("Idempotency-Replayed") != "true" || replay.Body.String() != first.Body.String() {
		t.Fatal("create did not replay the same result")
	}
	conflict := decodeResponse(t, call(admin, "POST", "/api/users", key(), identity), 409)
	if failure := conflict["error"].(object); failure["reason"] != "USER_EMAIL_CONFLICT" || failure["requestId"] != "oracle-directory-test" {
		t.Fatalf("unexpected duplicate email response: %v", failure)
	}
	identity["email"] = "alternate-" + suffix + "@example.test"
	conflict = decodeResponse(t, call(admin, "POST", "/api/users", key(), identity), 409)
	if reason := conflict["error"].(object)["reason"]; reason != "USER_USERNAME_CONFLICT" {
		t.Fatalf("duplicate username reason = %v", reason)
	}
	identity["username"] = "lead_" + suffix
	identity["name"] = label + " Lead"
	lead := decodeResponse(t, call(admin, "POST", "/api/users", key(), identity), 201)["data"].(object)["id"].(string)
	identity["email"] = "higher-" + suffix + "@example.test"
	identity["username"] = "higher_" + suffix
	identity["name"] = label + " Higher"
	higher := decodeResponse(t, call(admin, "POST", "/api/users", key(), identity), 201)["data"].(object)["id"].(string)
	paged := decodeResponse(t, call(admin, "GET", "/api/users?q="+suffix+"&roleScope=app&role=member&sort=name&page=2&pageSize=1", "", nil), 200)
	if paged["meta"].(object)["total"] != float64(3) || paged["data"].([]any)[0].(object)["id"] != lead {
		t.Fatalf("unexpected users page: %v", paged)
	}
	updated := decodeResponse(t, call(admin, "PATCH", "/api/users/"+member, key(), object{"username": nil, "name": label + " Updated"}), 200)["data"].(object)
	if updated["name"] != label+" Updated" || updated["username"] != nil {
		t.Fatalf("unexpected updated user: %v", updated)
	}
	decodeResponse(t, call(admin, "POST", "/api/users/"+member+"/disable", key(), nil), 200)
	decodeResponse(t, call(admin, "POST", "/api/users/"+member+"/enable", key(), nil), 200)
	const preferences = "/api/users/me/preferences"
	decodeResponse(t, call(member, "PUT", preferences+"/i18n.locale", "", object{"value": "en-US"}), 200)
	decodeResponse(t, call(member, "PUT", preferences+"/i18n.locale", "", object{"value": "ja-JP"}), 200)
	prefs := decodeResponse(t, call(member, "GET", preferences, "", nil), 200)["data"].(object)
	if prefs["i18n.locale"] != "ja-JP" {
		t.Fatalf("updated preference differs: %v", prefs)
	}
	const invitations = "/api/users/invitations"
	pending := decodeResponse(t, call(admin, "POST", invitations, "", object{"emails": []string{"invite-" + suffix + "@example.test"}, "locale": "ja-JP"}), 201)["data"].([]any)[0].(object)
	invitationID := pending["invitationId"].(string)
	oldURL := pending["inviteUrl"].(string)
	rotated := decodeResponse(t, call(admin, "POST", invitations+"/"+invitationID+"/resend?sendEmail=false", "", nil), 200)["data"].(object)
	newURL := rotated["inviteUrl"].(string)
	if newURL == oldURL {
		t.Fatal("invitation URL was not rotated")
	}
	_, token, _ := strings.Cut(newURL, "/invite/")
	lookup := decodeResponse(t, call("", "POST", invitations+"/lookup", "", object{"token": token}), 200)["data"].(object)
	if lookup["locale"] != "ja-JP" {
		t.Fatalf("invitation locale differs: %v", lookup)
	}
	decodeResponse(t, call(admin, "DELETE", invitations+"/"+invitationID, "", nil), 204)
	dept := func(method, path string, body any, status int) object {
		t.Helper()
		return decodeResponse(t, f.request(admin, method, path, body), status)
	}
	parent := dept("POST", "", object{"name": label, "parentId": nil}, 201)["data"].(object)["id"].(string)
	child := dept("POST", "", object{"name": "Child", "parentId": parent}, 201)["data"].(object)["id"].(string)
	duplicate := dept("POST", "", object{"name": label, "parentId": nil}, 409)["error"].(object)
	if duplicate["localizedMessage"].(object)["locale"] != "ja-JP" {
		t.Fatalf("missing request locale: %v", duplicate)
	}
	title := dept("POST", "/job-titles", object{"name": label}, 201)["data"].(object)["id"].(string)
	for _, a := range []struct {
		user, department string
		leader           bool
	}{{higher, parent, true}, {lead, child, true}, {member, child, false}} {
		dept("POST", "/users/"+a.user+"/replaceAssignments", object{"assignments": []object{selected(a.department, title, true, a.leader)}}, 200)
	}
	nameIDs := []string{child}
	for i := range 100 {
		nameIDs = append(nameIDs, fmt.Sprintf("missing-%055d", i))
	}
	names := dept("GET", "/names?ids="+strings.Join(nameIDs, ","), nil, 200)["data"].([]any)
	if len(names) != 1 || names[0].(object)["id"] != child {
		t.Fatalf("unexpected name lookup: %v", names)
	}
	candidates := dept("GET", "/candidates?departmentId="+parent+"&page=2&pageSize=1", nil, 200)
	if candidates["meta"].(object)["total"] != float64(3) || len(candidates["data"].([]any)) != 1 {
		t.Fatalf("unexpected subtree candidates: %v", candidates)
	}
	dept("GET", "/members?departmentId="+parent+"&includeDescendants=true", nil, 200)
	levels, err := NewDirectory(db).SuperiorsOf(ctx, member, 2, true)
	if err != nil || len(levels.Levels) != 2 || len(levels.Levels[0]) != 1 || levels.Levels[0][0].ID != lead || len(levels.Levels[1]) != 1 || levels.Levels[1][0].ID != higher {
		t.Fatalf("unexpected assigned levels: %+v, %v", levels, err)
	}
	resolved := decodeResponse(t, call(admin, "POST", "/api/users/scopes/resolve", "", object{
		"subjectId": member,
		"conditions": []object{{"type": "department.subjectSuperiors", "params": object{"level": 2, "type": "direct"}}},
	}), 200)["data"].(object)
	if ids := resolved["userIds"].([]any); len(ids) != 1 || ids[0] != higher {
		t.Fatalf("scope resolved unexpected superiors: %v", resolved)
	}
}
