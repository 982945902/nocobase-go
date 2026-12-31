package department

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
	"nocobase.local/server/internal/stockdb"
)

type fixture struct {
	t       *testing.T
	db      *sql.DB
	handler http.Handler
}

func openSQLiteFixture(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "directory.sqlite")
	if reference := os.Getenv("DEPARTMENT_REFERENCE_SQLITE"); reference != "" {
		contents, err := os.ReadFile(reference)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rwc&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if os.Getenv("DEPARTMENT_REFERENCE_SQLITE") == "" {
		if _, err := stockdb.Install(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func openPostgresFixture(t *testing.T, socket string) *sql.DB {
	t.Helper()
	ctx := t.Context()
	storage := t.TempDir()
	settings := config.Database{Dialect: "postgres", Database: "postgres", Host: socket, Port: 5432, Username: "nbparity"}
	adminManager, err := database.NewManager(settings, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminManager.Close() })
	admin, err := adminManager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	name := "nb_department_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name+` TEMPLATE nocobase_reference`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP DATABASE `+name); err != nil {
			t.Error(err)
		}
	})
	settings.Database = name
	manager, err := database.NewManager(settings, storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	db, err := manager.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func testFixture(t *testing.T) fixture {
	t.Helper()
	var db *sql.DB
	if socket := os.Getenv("DEPARTMENT_POSTGRES_SOCKET"); socket != "" {
		db = openPostgresFixture(t, socket)
	} else {
		db = openSQLiteFixture(t)
	}
	f := fixture{t: t, db: db}
	for id, name := range map[string]string{"department-test-admin": "Directory Test Admin", "department-test-a": "Alice Directory Test", "department-test-b": "Bob Directory Test"} {
		f.exec(`INSERT INTO "user" (id,name,email,username,created_at,updated_at) VALUES (?,?,?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, id, name, id+"@example.test", id)
	}
	f.exec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('department-test-root','root','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP) ON CONFLICT(key) DO NOTHING`)
	f.exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('department-test-root','user','department-test-admin','root',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	mux := http.NewServeMux()
	acl := authorization.New(db)
	keys := apikeys.New(db, acl)
	err := RegisterWithCredentials(mux, db, func(r *http.Request) (authorization.Principal, error) {
		if r.Header.Get("Cookie") != "" {
			return authorization.Principal{}, apierror.New(apierror.Options{Status: apierror.PermissionDenied, Reason: "INVALID_CSRF_ORIGIN", Domain: "authentication", Message: "The request origin is not trusted."})
		}
		id := r.Header.Get("Test-Actor")
		return authorization.Principal{Type: authorization.UserPrincipal, ID: id}, nil
	}, acl, keys.Resolve)
	if err != nil {
		t.Fatal(err)
	}
	f.handler = apierror.ServeMux(mux)
	return f
}

func (f fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) request(actor, method, path string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var input string
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Error(err)
			return httptest.NewRecorder()
		}
		input = string(raw)
	}
	r := httptest.NewRequest(method, "/api/departments"+path, strings.NewReader(input))
	r.Header.Set("Test-Actor", actor)
	r.Header.Set("Accept-Language", "ja-JP")
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, r)
	return response
}

const testAdmin = "department-test-admin"
const testAlice = "department-test-a"
const testBob = "department-test-b"

func decodeResponse(t *testing.T, response *httptest.ResponseRecorder, status int) object {
	t.Helper()
	if response.Code != status {
		t.Fatalf("status %d, want %d: %s", response.Code, status, response.Body.String())
	}
	if status == 204 {
		return nil
	}
	var payload object
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (f fixture) call(method, path string, body any, status int) object {
	f.t.Helper()
	return decodeResponse(f.t, f.request(testAdmin, method, path, body), status)
}

func (f fixture) department(name string, parent any) string {
	f.t.Helper()
	return f.call("POST", "", object{"name": name, "parentId": parent}, 201)["data"].(object)["id"].(string)
}

func selected(department string, title any, primary, leader bool) object {
	return object{"departmentId": department, "jobTitleId": title, "isPrimary": primary, "isLeader": leader}
}

func (f fixture) replace(user string, status int, assignments ...object) object {
	f.t.Helper()
	return f.call("POST", "/users/"+user+"/replaceAssignments", object{"assignments": assignments}, status)
}

func TestDepartmentHistoryAndPickerAccess(t *testing.T) {
	f := testFixture(t)
	decodeResponse(t, f.request("", "GET", "/me?unexpected=1", nil), 401)
	decodeResponse(t, f.request(testAlice, "GET", "/tree", nil), 403)
	decodeResponse(t, f.request(testAlice, "GET", "/me?unexpected=1", nil), 400)
	decodeResponse(t, f.request(testAlice, "GET", "/candidates", nil), 403)
	root := f.department("Operations", nil)
	left := f.department("Engineering", root)
	right := f.department("Quality", root)
	duplicate := f.call("POST", "", object{"name": "Operations", "parentId": nil}, 409)
	if locale := duplicate["error"].(object)["localizedMessage"].(object)["locale"]; locale != "ja-JP" {
		t.Fatalf("locale = %v", locale)
	}
	f.call("PATCH", "/"+root, object{"parentId": left}, 400)
	title := f.call("POST", "/job-titles", object{"name": "Engineer"}, 201)["data"].(object)["id"]
	unused := f.call("POST", "/job-titles", object{"name": "Unused"}, 201)["data"].(object)["id"].(string)
	f.call("DELETE", "/job-titles/"+unused, nil, 204)
	refused := f.call("POST", "/"+left+"/addMembers", object{"members": []object{
		{"userId": testAlice, "jobTitleId": nil, "isLeader": false},
		{"userId": "missing-person", "jobTitleId": nil, "isLeader": false},
	}}, 400)
	if refused["error"].(object)["reason"] != "USER_NOT_ELIGIBLE" {
		t.Fatalf("ineligible account response = %v", refused)
	}
	f.call("POST", "/"+left+"/addMembers", object{"members": []object{{"userId": testAlice, "jobTitleId": title, "isLeader": false}}}, 200)
	f.replace(testAlice, 200, selected(left, title, true, false), selected(right, nil, false, false))
	f.call("PATCH", "/"+root, object{"leaderIds": []string{testBob}}, 200)
	me := decodeResponse(t, f.request(testAlice, "GET", "/me", nil), 200)["data"].([]any)
	if len(me) != 2 || me[0].(object)["path"] != "Operations/Engineering" {
		t.Fatalf("personal assignments = %v", me)
	}
	options := decodeResponse(t, f.request(testAlice, "GET", "/options?source=mine&search=Engineering", nil), 200)["data"].([]any)
	selectable := make(map[any]any, len(options))
	for _, option := range options {
		entry := option.(object)
		selectable[entry["id"]] = entry["selectable"]
	}
	if len(options) != 2 || selectable[root] != false || selectable[left] != true {
		t.Fatalf("options = %v", options)
	}
	view := f.call("GET", "/members?departmentId="+root+"&includeDescendants=true&orderBy=name", nil, 200)["data"].([]any)
	if len(view) != 2 || len(view[0].(object)["assignments"].([]any)) != 2 {
		t.Fatalf("subtree members = %v", view)
	}
	candidates := f.call("GET", "/candidates?departmentId="+root+"&q=Directory%20Test", nil, 200)
	if total := candidates["meta"].(object)["total"]; total != float64(2) {
		t.Fatalf("subtree candidates total = %v", total)
	}
	f.exec(`INSERT INTO authorization_permission_sets (id,key,grants,created_at,updated_at) VALUES ('department-test-picker','department-test-picker',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `[{"resource":{"type":"resource","id":"users"},"actions":[{"action":"view","policy":{"type":"composite","scopes":{"user":"users.self"}}}]}]`)
	f.exec(`INSERT INTO authorization_permission_set_assignments (id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('department-test-picker','user',?,'department-test-picker',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, testAlice)
	limited := decodeResponse(t, f.request(testAlice, "GET", "/candidates?departmentId="+root, nil), 200)
	if got := limited["data"].([]any); len(got) != 1 || got[0].(object)["id"] != testAlice {
		t.Fatalf("scoped candidates = %v", limited)
	}
	f.call("PATCH", "/job-titles/"+title.(string), object{"enabled": false}, 200)
	f.replace(testAlice, 400, selected(right, title, true, false))
	used := f.call("GET", "/job-titles?status=disabled", nil, 200)["data"].([]any)[0].(object)
	if used["everUsed"] != true || used["activeCount"] != float64(1) {
		t.Fatalf("job title usage = %v", used)
	}
	f.call("DELETE", "/job-titles/"+title.(string), nil, 400)
	current := f.call("GET", "/"+left, nil, 200)["data"].(object)
	remove := func(expected object) object {
		return object{"members": object{"expected": expected, "groups": []object{}, "default": object{"departmentId": right}}, "records": object{"mode": "transfer", "departmentId": right}}
	}
	conflict := f.call("POST", "/"+left+"/remove", remove(object{"count": 1, "version": "stale"}), 409)["error"].(object)
	if fields, ok := conflict["metadata"].(object); !ok || len(fields) != 0 || conflict["reason"] != "MEMBERS_CHANGED" {
		t.Fatalf("unexpected membership conflict: %v", conflict)
	}
	f.call("POST", "/"+left+"/remove", remove(object{"count": current["memberCount"], "version": current["membersVersion"]}), 204)
	var primary string
	if err := f.db.QueryRow(`SELECT department_id FROM "user" WHERE id=?`, testAlice).Scan(&primary); err != nil || primary != right {
		t.Fatalf("stored primary = %q, %v", primary, err)
	}
	var ancestor string
	if err := f.db.QueryRow(`SELECT ancestor_id FROM department_scope_entries WHERE department_id=? AND mode='self'`, left).Scan(&ancestor); err != nil || ancestor != right {
		t.Fatalf("transferred record scope = %q, %v", ancestor, err)
	}
	limit, err := scopeRecords(t.Context(), f.db, testBob, "user", true)
	if err != nil || !slices.Contains(limit.IDs, testAlice) || slices.Contains(limit.IDs, testAdmin) {
		t.Fatalf("department record scope = %v, %v", limit, err)
	}
	superiors, err := NewDirectory(f.db).SuperiorsOf(t.Context(), testAlice, 2, true)
	if err != nil || superiors.Fallback != "directSourceUnavailable" || len(superiors.Levels) != 1 || superiors.Levels[0][0].ID != testBob {
		t.Fatalf("reporting line = %v, %v", superiors, err)
	}
	names := f.call("GET", "/names?ids="+left+","+right, nil, 200)["data"].([]any)
	if len(names) != 2 || names[0].(object)["deleted"] != true {
		t.Fatalf("historical names = %v", names)
	}
	f.exec(`UPDATE "user" SET department_id=NULL WHERE id=?`, testAlice)
	sync := f.call("POST", "/users/syncPrimaryDepartments", object{"dryRun": true}, 200)["data"].(object)
	if sync["updated"] != float64(1) {
		t.Fatalf("dry-run sync = %v", sync)
	}
	f.call("POST", "/users/syncPrimaryDepartments", object{}, 200)
	if err := f.db.QueryRow(`SELECT department_id FROM "user" WHERE id=?`, testAlice).Scan(&primary); err != nil || primary != right {
		t.Fatalf("synchronized primary = %q, %v", primary, err)
	}
	f.call("GET", "/search?q=Quality", nil, 200)
	f.call("GET", "/people?departmentId="+right+"&scope=department", nil, 200)
	archive := f.call("GET", "/"+right, nil, 200)["data"].(object)
	f.call("POST", "/"+right+"/remove", object{
		"members": object{"expected": object{"count": archive["memberCount"], "version": archive["membersVersion"]}, "groups": []object{}, "default": "leave"},
		"records": object{"mode": "archive"},
	}, 204)
	var scopeRows int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM department_scope_entries WHERE department_id IN (?,?)`, left, right).Scan(&scopeRows); err != nil || scopeRows != 0 {
		t.Fatalf("scope rows after archiving the transfer destination = %d, %v", scopeRows, err)
	}
}

func TestDepartmentKeyAdmission(t *testing.T) {
	f := testFixture(t)
	issue := func(id, secret string, permissions any) {
		hash := sha256.Sum256([]byte(secret))
		f.exec(`INSERT INTO apikey (id,key,reference_id,rate_limit_enabled,created_at,updated_at,permissions) VALUES (?,?,?,FALSE,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, id, base64.RawURLEncoding.EncodeToString(hash[:]), testAdmin, permissions)
	}
	issue("dept-unrestricted-test", "department-test-personal-key", nil)
	issue("dept-scoped-test", "department-test-scoped-key", `{"$v":"2","grants":[{"resource":{"type":"resource","id":"department"},"actions":[{"action":"read"}]}]}`)
	call := func(method, path, body, key string, cookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/departments"+path, strings.NewReader(body))
		r.Header.Set(apikeys.Header, key)
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if cookie {
			r.Header.Set("Cookie", "session=ambient")
		}
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w
	}
	const unrestricted = "department-test-personal-key"
	const scoped = "department-test-scoped-key"
	decodeResponse(t, call("GET", "/me", "", unrestricted, false), 200)
	decodeResponse(t, call("GET", "/tree", "", scoped, false), 200)
	decodeResponse(t, call("GET", "/me", "", scoped, false), 403)
	body := `{"name":"API Division","parentId":null}`
	decodeResponse(t, call("POST", "", body, scoped, false), 403)
	decodeResponse(t, call("POST", "", body, unrestricted, true), 403)
	decodeResponse(t, call("POST", "", body, unrestricted, false), 201)
}

func TestReportingCycleRollbackAndConcurrentNameValidation(t *testing.T) {
	f := testFixture(t)
	a, b := f.department("A", nil), f.department("B", nil)
	f.replace(testAlice, 200, selected(a, nil, true, false), selected(b, nil, false, true))
	response := f.replace(testBob, 400, selected(b, nil, true, false), selected(a, nil, false, true))
	if response["error"].(object)["reason"] != "REPORTING_CYCLE" {
		t.Fatalf("cycle response = %v", response)
	}
	members := f.call("GET", "/users/"+testBob, nil, 200)["data"].(object)["assignments"].([]any)
	if len(members) != 0 {
		t.Fatalf("rejected change persisted: %v", members)
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wg.Go(func() {
			statuses <- f.request(testAdmin, "POST", "", object{"name": "One Winner", "parentId": nil}).Code
		})
	}
	wg.Wait()
	first, second := <-statuses, <-statuses
	if first+second != 201+409 || (first != 201 && first != 409) {
		t.Fatalf("parallel create returned %d and %d", first, second)
	}
}
