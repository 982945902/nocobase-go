package application

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
)

func TestPackagedPostgresOrganizationMutationAtomicity(t *testing.T) {
	dist, host := os.Getenv("NB_EXTENSION_PG_DIST"), os.Getenv("NB_DATABASE_TEST_PG_HOST")
	if dist == "" || host == "" || os.Getenv("NB_DATABASE_TEST_PG_USERNAME") == "" {
		t.Skip("requires a packaged Organization profile and a private PostgreSQL Unix socket")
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
	if !cfg.HasPlugin("organization") || !cfg.HasPlugin("users") {
		t.Fatal("NB_EXTENSION_PG_DIST must point to a packaged profile with Organization and Users")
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
	const departments = "organization/departments"
	const transfer = "organization/members/transfer"
	user := create("users", fmt.Sprintf(`{"username":"transferperson","name":"Transfer Person","email":"transferperson@example.test","password":%q}`, password))
	source := create(departments, `{"name":"Source","parentId":null}`)
	target := create(departments, fmt.Sprintf(`{"name":"Target","parentId":%q}`, source))
	checkScopes := organizationScopeCheck(t, app, user, source, target)
	checkScopes(false, false)
	send(admin, http.MethodPost, departments+"/"+source+"/members", fmt.Sprintf(`{"userIds":[%q]}`, user), http.StatusOK, nil)
	payload := func(dryRun bool) string {
		return fmt.Sprintf(`{"userIds":[%q],"departmentId":%q,"previousMain":"keep","dryRun":%t}`, user, target, dryRun)
	}

	type state struct{ revision, primary, assignments string }
	snapshot := func() state {
		t.Helper()
		var s state
		err := app.db.QueryRowContext(ctx, `SELECT r.revision, COALESCE(u.department_id::text, ''),
			(SELECT COALESCE(json_agg(a ORDER BY a.id)::text, '[]') FROM organization_assignments a WHERE a.user_id = u.id)
			FROM organization_revision r CROSS JOIN "user" u WHERE r.id = 1 AND u.id = $1`, user).Scan(&s.revision, &s.primary, &s.assignments)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	checkScopes(true, false)
	before := snapshot()
	if before.revision == "" || before.primary != source || before.assignments == "[]" {
		t.Fatalf("initial assignment or primary projection missing: %+v", before)
	}
	assertState := func(step string, want state) {
		t.Helper()
		if got := snapshot(); got != want {
			t.Fatalf("%s changed the revision, assignments, or primary projection\ngot  %+v\nwant %+v", step, got, want)
		}
	}

	if !t.Run("write lock", func(t *testing.T) {
		ctx := t.Context()
		lock, err := app.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback()
		var locker int
		if err := lock.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM organization_write_lock WHERE id = 1 FOR UPDATE`).Scan(&locker); err != nil {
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
		assertProblem := func(res *httptest.ResponseRecorder, status int, reason string) {
			t.Helper()
			var reply struct{ Error struct{ Reason string } }
			if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil || res.Code != status || reply.Error.Reason != reason {
				t.Fatalf("got HTTP %d (%s), want %d (%s): %v", res.Code, reply.Error.Reason, status, reason, err)
			}
		}

		invalidCtx, stopInvalid := context.WithTimeout(ctx, 2*time.Second)
		defer stopInvalid()
		invalid := fmt.Sprintf(`{"userIds":[],"departmentId":%q,"previousMain":"keep"}`, target)
		assertProblem(await("invalid transfer", start(invalidCtx, invalid), 2*time.Second), http.StatusBadRequest, "INVALID_INPUT")

		requestCtx, cancelRequest := context.WithCancel(ctx)
		defer cancelRequest()
		cancelled := start(requestCtx, payload(false))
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

		busyCtx, stopBusy := context.WithTimeout(ctx, 8*time.Second)
		defer stopBusy()
		assertProblem(await("contended transfer", start(busyCtx, payload(false)), 8*time.Second), http.StatusConflict, "ORGANIZATION_BUSY")
	}) {
		return
	}
	assertState("lock contention and cancellation", before)

	change := func(dryRun bool, want int) map[string]any {
		t.Helper()
		var reply struct{ Data map[string]any }
		send(admin, http.MethodPost, transfer, payload(dryRun), want, &reply)
		return reply.Data
	}
	exec := func(query string) {
		t.Helper()
		ddlCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if _, err := app.db.ExecContext(ddlCtx, query); err != nil {
			t.Fatal(err)
		}
	}
	// NOT VALID leaves the fixture's existing projection in place and rejects a new one.
	exec(`ALTER TABLE "user" ADD CONSTRAINT reject_test_projection CHECK (department_id IS NULL) NOT VALID`)
	preview := change(true, http.StatusOK)
	if !reflect.DeepEqual(preview["done"], []any{user}) {
		t.Fatalf("preview did not plan the transfer: %+v", preview)
	}
	assertState("preview of a change", before)
	change(false, http.StatusInternalServerError)
	assertState("failed primary projection", before)
	checkScopes(true, false)
	exec(`ALTER TABLE "user" DROP CONSTRAINT reject_test_projection`)

	if got := change(false, http.StatusOK); !reflect.DeepEqual(got, preview) {
		t.Fatalf("retry differs from preview\ngot  %+v\nwant %+v", got, preview)
	}
	checkScopes(true, true)
	committed := snapshot()
	if committed.revision == before.revision || committed.revision == "" || committed.primary != target || committed.assignments == before.assignments {
		t.Fatalf("committed transfer did not advance revision, assignments, and projection: %+v", committed)
	}
	noop := change(true, http.StatusOK)
	if !reflect.DeepEqual(noop["done"], []any{}) || !reflect.DeepEqual(noop["skipped"], []any{user}) {
		t.Fatalf("preview did not report the no-op transfer: %+v", noop)
	}
	assertState("preview of a no-op", committed)
	if got := change(false, http.StatusOK); !reflect.DeepEqual(got, noop) {
		t.Fatalf("no-op differs from preview\ngot  %+v\nwant %+v", got, noop)
	}
	assertState("no-op transfer", committed)
}

func organizationScopeCheck(t *testing.T, app *Application, user, source, target string) func(bool, bool) {
	t.Helper()
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := app.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE org_test_records(id varchar(64) PRIMARY KEY,owner_id varchar(64),department_id varchar(36))`)
	exec(`INSERT INTO "__nocobase_collection_metadata"(name,document,revision,created_at,updated_at) VALUES ('orgTestRecords',$1,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `{"version":1,"name":"orgTestRecords","fields":{"id":{"type":"string"},"ownerId":{"type":"string"},"departmentId":{"type":"string"}}}`)
	exec(`INSERT INTO org_test_records VALUES ('mine',$1,NULL),('parent',NULL,$2),('child',NULL,$3),('outside',NULL,NULL)`, user, source, target)
	checks := []authorization.Check{authorization.ActionAccess("orgTestRecords", "mine"), authorization.ActionAccess("orgTestRecords", "below")}
	for _, check := range checks {
		if err := app.authz.Register(check, authorization.ActionOptions{Collection: "orgTestRecords", Operation: "read", RecordAccess: []string{"organization.myDepartments", "organization.myDepartmentsAndBelow"}}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO authorization_permission_sets(id,key,grants,created_at,updated_at) VALUES ('org-scopes','org-scopes',$1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, `[{"resource":{"type":"resource","id":"orgTestRecords"},"actions":[{"action":"mine","policy":{"type":"composite","scopes":{"orgTestRecords":"organization.myDepartments"}}},{"action":"below","policy":{"type":"composite","scopes":{"orgTestRecords":"organization.myDepartmentsAndBelow"}}}]}]`)
	exec(`INSERT INTO authorization_permission_set_assignments(id,subject_type,subject_id,permission_set_key,created_at,updated_at) VALUES ('org-scopes','user',$1,'org-scopes',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, user)
	return func(parent, child bool) {
		t.Helper()
		permissions, err := app.authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: user})
		if err != nil {
			t.Fatal(err)
		}
		subjects, err := permissions.Subjects()
		if err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]bool{source: parent || child, target: child} {
			if slices.Contains(subjects, authorization.Subject{Type: "organization.department", ID: id}) != want {
				t.Fatalf("wrong inherited organization membership for %s", id)
			}
		}
		for i, check := range checks {
			policy, err := permissions.Policy(ctx, check)
			if err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{"mine": parent || child, "parent": parent, "child": child || i == 1 && parent, "outside": false} {
				if policy.Allows(id) != want {
					t.Fatalf("%s policy: %s visibility, want %t", check.Action, id, want)
				}
			}
		}
	}
}
