package application

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
)

func TestPackagedPostgresDepartmentDirectory(t *testing.T) {
	dist, host := os.Getenv("NB_DEPARTMENT_PG_DIST"), os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if dist == "" || host == "" || os.Getenv("NB_DATABASE_TEST_PG_USERNAME") == "" {
		t.Skip("requires a packaged Department profile and a private PostgreSQL Unix socket")
	}
	if !filepath.IsAbs(host) {
		t.Fatal("PostgreSQL host must be an absolute Unix socket directory")
	}
	if info, err := os.Stat(filepath.Join(host, ".s.PGSQL.5432")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatal("private PostgreSQL Unix socket unavailable")
	}
	t.Setenv("PGPORT", "5432")
	env := postgresEnv(t)
	password := rand.Text()
	env["AUTH_SECRET"] = rand.Text() + rand.Text()
	env["INITIAL_ADMIN_USERNAME"] = "testroot"
	env["INITIAL_ADMIN_PASSWORD"] = password
	env["APP_BASE_PATH"] = "/main"
	cfg, err := config.Load(config.Options{Root: t.TempDir(), CodeDir: dist, BaseEnv: env})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HasPlugin("department") || !cfg.HasPlugin("users") {
		t.Fatal("NB_DEPARTMENT_PG_DIST must point to a packaged profile with Department and Users")
	}
	ctx := t.Context()
	app, err := Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	send := pluginRequests(t, &app)
	admin := send(nil, http.MethodPost, "auth/sign-in/username", fmt.Sprintf(`{"username":"testroot","password":%q}`, password), http.StatusOK, nil)
	create := func(route, body string) string {
		t.Helper()
		var reply struct{ Data struct{ ID string } }
		send(admin, http.MethodPost, route, body, http.StatusCreated, &reply)
		if reply.Data.ID == "" {
			t.Fatalf("%s creation returned no ID", route)
		}
		return reply.Data.ID
	}
	const departments = "departments"
	user := create("users", fmt.Sprintf(`{"username":"transferperson","name":"Transfer Person","email":"transferperson@example.test","password":%q}`, password))
	source := create(departments, `{"name":"Source","parentId":null}`)
	target := create(departments, fmt.Sprintf(`{"name":"Target","parentId":%q}`, source))
	leader := create("users", fmt.Sprintf(`{"username":"deptleader","name":"Team Leader","email":"deptleader@example.test","password":%q}`, password))
	dir := app.plugins.DepartmentDirectory
	add := func(id string, lead bool) string {
		return fmt.Sprintf(`{"members":[{"userId":%q,"jobTitleId":null,"isLeader":%t}]}`, id, lead)
	}
	send(admin, http.MethodPost, departments+"/"+target+"/addMembers", add(user, false), 200, nil)
	transfer := departments + "/" + source + "/addMembers"
	body := add(leader, true)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE dept_test_records(id varchar(64) PRIMARY KEY,owner_id varchar(64),department_id varchar(36))`)
	exec(`INSERT INTO "__nocobase_collection_metadata"(name,document,revision,created_at,updated_at) VALUES ('deptTestRecords',$1,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `{"version":1,"name":"deptTestRecords","fields":{"id":{"type":"string"},"ownerId":{"type":"string"},"departmentId":{"type":"string"}}}`)
	exec(`INSERT INTO dept_test_records VALUES ('mine',$1,NULL),('parent',NULL,$2),('child',NULL,$3),('outside',NULL,NULL)`, leader, source, target)
	checks := []authorization.Check{authorization.ActionAccess("deptTestRecords", "mine"), authorization.ActionAccess("deptTestRecords", "below")}
	for _, check := range checks {
		if err := app.authz.Register(check, authorization.ActionOptions{Collection: "deptTestRecords", Operation: "read", RecordAccess: []string{"department.myDepartment", "department.myDepartmentAndBelow"}}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) VALUES ('dept-scopes','dept-scopes',$1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `[{"resource":{"type":"resource","id":"deptTestRecords"},"actions":[{"action":"mine","policy":{"type":"composite","scopes":{"deptTestRecords":"department.myDepartment"}}},{"action":"below","policy":{"type":"composite","scopes":{"deptTestRecords":"department.myDepartmentAndBelow"}}}]}]`)
	exec(`INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('dept-scopes','user',$1,'dept-scopes',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, leader)
	assertAccess := func(hasParent, hasChild bool) {
		t.Helper()
		p, err := app.authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: leader})
		if err != nil {
			t.Fatal(err)
		}
		for i, check := range checks {
			policy, err := p.Policy(ctx, check)
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{"mine": false, "parent": hasParent, "child": i == 1 && hasChild, "outside": false} {
				if policy.Allows(id) != want {
					t.Fatalf("%s %s: expected visibility %t", check.Action, id, want)
				}
			}
		}
	}
	assertAccess(false, false)
	if !t.Run("write lock", func(t *testing.T) {
		ctx := t.Context()
		lock, err := app.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback()
		var locker int
		if err := lock.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(hashtext('nocobase.department:directory'))`).Scan(&locker); err != nil {
			t.Fatal(err)
		}
		start := func(ctx context.Context, body string) <-chan *httptest.ResponseRecorder {
			const origin = "http://localhost:13000"
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, origin+"/main/api/"+transfer, strings.NewReader(body))
			req.RemoteAddr = "192.0.2.1:1234"
			req.Header.Set("Origin", origin)
			req.Header.Set("Content-Type", "application/json")
			for _, cookie := range admin {
				req.AddCookie(cookie)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				res := httptest.NewRecorder()
				app.ServeHTTP(res, req)
				done <- res
			}()
			return done
		}
		await := func(step string, done <-chan *httptest.ResponseRecorder, limit time.Duration) *httptest.ResponseRecorder {
			t.Helper()
			select {
			case res := <-done:
				return res
			case <-time.After(limit):
				t.Fatalf("%s did not return while the write lock was held", step)
				return nil
			}
		}
		requestCtx, cancelRequest := context.WithCancel(ctx)
		defer cancelRequest()
		cancelled := start(requestCtx, body)
		assertBlocked := func(want bool) {
			t.Helper()
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var blocked bool
				err := app.db.QueryRowContext(checkCtx, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
					AND $1 = ANY(pg_blocking_pids(pid)))`, locker).Scan(&blocked)
				if err != nil {
					t.Fatalf("waiting for PostgreSQL blocked=%t: %v", want, err)
				}
				if blocked == want {
					return
				}
				select {
				case <-tick.C:
				case <-checkCtx.Done():
					t.Fatalf("PostgreSQL blocked=%t, want %t", blocked, want)
				}
			}
		}
		assertBlocked(true)
		cancelRequest()
		await("cancelled transfer", cancelled, 2*time.Second)
		assertBlocked(false)
	}) {
		return
	}
	exec(`ALTER TABLE "user" ADD CONSTRAINT reject_dept_projection CHECK (department_id IS NULL) NOT VALID`)
	send(admin, http.MethodPost, transfer, body, 500, nil)
	assertAccess(false, false)
	var count int
	if err := app.db.QueryRowContext(ctx, `SELECT count(*) FROM department_assignments WHERE user_id=$1`, leader).Scan(&count); err != nil || count != 0 {
		t.Fatalf("assignment persisted after rejected primary: %d, %v", count, err)
	}
	exec(`ALTER TABLE "user" DROP CONSTRAINT reject_dept_projection`)
	send(admin, http.MethodPost, transfer, body, 200, nil)
	assertAccess(true, true)
	nodes, err := dir.DepartmentsByID(ctx, []string{target})
	if err != nil || !slices.Equal(nodes[target].AncestorIDs, []string{source}) {
		t.Fatalf("child ancestry: %v, %v", nodes, err)
	}
	jobs, err := dir.DepartmentsOf(ctx, []string{user})
	if err != nil || len(jobs[user]) != 1 || !jobs[user][0].IsPrimary || jobs[user][0].ID != target {
		t.Fatalf("primary department: %v, %v", jobs, err)
	}
	members, err := dir.MembersOf(ctx, []string{source, target}, true)
	if err != nil || len(members) != 2 {
		t.Fatalf("unique members: %d, %v", len(members), err)
	}
	leaders, err := dir.LeadersOf(ctx, []string{source})
	if err != nil || len(leaders[source]) != 1 || leaders[source][0].ID != leader {
		t.Fatalf("leader resolution failed: %v", err)
	}
	chain, err := dir.SuperiorsOf(ctx, user, 3, true)
	if err != nil || chain.Fallback != "directSourceUnavailable" || len(chain.Levels) != 1 || len(chain.Levels[0]) != 1 || chain.Levels[0][0].ID != leader {
		t.Fatalf("expected ancestor leader as fallback: %v", err)
	}
	send(admin, http.MethodPatch, departments+"/"+target, `{"parentId":null}`, 200, nil)
	assertAccess(true, false)
	chain, err = dir.SuperiorsOf(ctx, user, 3, false)
	if err != nil || len(chain.Levels) != 0 {
		t.Fatalf("stale reporting chain: %v", err)
	}
}
