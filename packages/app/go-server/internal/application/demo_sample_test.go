package application

import (
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nocobase.local/server/internal/config"
)

func TestPostgresDemoSample(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		slug       = "demo-sample"
		owner      = "@local/app-plugin-" + slug
		asset      = "../../../../plugins/app-plugin-demo-mode/skills/nocobase-app-plugin-demo-mode/assets/minimal-demo"
		deployment = `"demoMode":{"enabled":true},"pluginQueryGrants":{"` + owner + `":{
			"demoprojects":{"select":["id"],"insert":["id","title","ownerId","createdAt"],"delete":["id"]},
			"demotasks":{"select":["id","assigneeId","title","state"],"insert":["id","projectId","title","assigneeId","state","createdAt"],"delete":["id"]}
		}}`
		dataRoute    = "demoMode/data"
		accountRoute = "demoMode/accounts/"
		taskRoute    = "demoProjects/tasks"
		language     = `{"language":"en-US"}`
	)
	root, env := stageThirdPartyPluginPackages(t, []string{"@nocobase/app-plugin-demo-mode"}, func(pkg, owner, _ string) string {
		check(os.CopyFS(filepath.Join(pkg, "server"), os.DirFS(filepath.Join(asset, "server"))))
		check(os.CopyFS(filepath.Join(pkg, "database", "migrations"), os.DirFS(filepath.Join(asset, "database", "main", "migrations"))))
		return `
import { defineServerPlugin } from '@nocobase/app-server/plugins';
import { DemoProvider } from './server/providers/demo.js';
import { demoProjectRoutes } from './server/routes/demo-projects.js';
export default defineServerPlugin({
  packageName: '` + owner + `',
  baseDir: import.meta.dirname,
  database: { migrations: './database/migrations' },
  serviceProviders: [DemoProvider],
  routes: [demoProjectRoutes],
});`
	}, slug)
	env["SECRETS_KEYS"] = "1:" + rand.Text() + rand.Text()
	load := func(settings string) config.Config {
		t.Helper()
		check(os.WriteFile(filepath.Join(root, "config.json"), []byte(settings), 0600))
		cfg, err := config.Load(config.Options{Root: root, BaseEnv: env})
		check(err)
		return cfg
	}
	cfg := load(`{` + deployment + `,"pluginDemoDataset":"` + owner + `"}`)
	check(Provision(ctx, cfg))
	app, err := Start(ctx, cfg)
	check(err)
	defer func() {
		if app != nil {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	send := pluginRequests(t, &app)
	admin := send(nil, http.MethodPost, "auth/sign-in/username", `{"username":"testroot","password":"`+env["INITIAL_ADMIN_PASSWORD"]+`"}`, http.StatusOK, nil)

	type dataView struct {
		DatasetID, State, Language   string
		Available, CanManage, Present bool
		Counts                        map[string]int
		Records                       int
		Accounts                      []struct{ Username string }
		Importing                     *struct{ Percent int }
	}
	readStatus := func() dataView {
		t.Helper()
		var reply struct{ Data dataView }
		send(admin, http.MethodGet, dataRoute, "", http.StatusOK, &reply)
		if !reply.Data.Available || !reply.Data.CanManage || reply.Data.DatasetID != "project-demo" {
			t.Fatal("sample dataset is unavailable to the administrator")
		}
		return reply.Data
	}
	assertEmpty := func() {
		t.Helper()
		v := readStatus()
		if v.Present || v.State != "" || v.Records != 0 || len(v.Counts) != 0 || len(v.Accounts) != 0 || v.Importing != nil {
			t.Fatalf("expected an empty dataset, got state %q, %d tracked records and counts %v", v.State, v.Records, v.Counts)
		}
	}
	waitReady := func(operation string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			v := readStatus()
			if v.State == "ready" {
				if !v.Present || v.Importing != nil || v.Language != "en-US" || len(v.Counts) != 3 || v.Counts["accounts"] != 2 || v.Counts["demoprojects"] != 1 || v.Counts["demotasks"] != 2 {
					t.Fatalf("%s produced unexpected dataset state or counts %v", operation, v.Counts)
				}
				if len(v.Accounts) != 2 || v.Accounts[0].Username != "demo_alex" || v.Accounts[1].Username != "demo_sam" {
					t.Fatalf("%s produced unexpected demo accounts", operation)
				}
				return
			}
			if v.State == "failed" || time.Now().After(deadline) {
				t.Fatalf("%s did not reach ready state, got %q", operation, v.State)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	visitors := []struct{ username, title, state string }{
		{"demo_alex", "Review the first issue", "completed"},
		{"demo_sam", "Prepare the next issue", "pending"},
	}
	assertTasks := func(session pluginSession, title, state string) string {
		t.Helper()
		var reply struct{ Data []struct{ ID, Title, State string } }
		send(session, http.MethodGet, taskRoute, "", http.StatusOK, &reply)
		if len(reply.Data) != 1 || reply.Data[0].ID == "" || reply.Data[0].Title != title || reply.Data[0].State != state {
			t.Fatalf("expected only task %q (%s), got %+v", title, state, reply.Data)
		}
		return reply.Data[0].ID
	}

	assertEmpty()
	for _, visitor := range visitors {
		send(nil, http.MethodPost, accountRoute+visitor.username+"/signIn", "", http.StatusNotFound, nil)
	}
	send(nil, http.MethodGet, taskRoute, "", http.StatusUnauthorized, nil)

	send(admin, http.MethodPost, dataRoute+"/import", language, http.StatusOK, nil)
	waitReady("import")
	sessions := make([]pluginSession, len(visitors))
	taskIDs := make([]string, len(visitors))
	for i, visitor := range visitors {
		var reply struct {
			Data struct {
				Username, Role string
				Current        bool
			}
		}
		sessions[i] = send(nil, http.MethodPost, accountRoute+visitor.username+"/signIn", "", http.StatusOK, &reply)
		if len(sessions[i]) == 0 || reply.Data.Username != visitor.username || reply.Data.Role != "Project member" || !reply.Data.Current {
			t.Fatalf("sign-in did not select %s", visitor.username)
		}
		taskIDs[i] = assertTasks(sessions[i], visitor.title, visitor.state)
	}
	if taskIDs[0] == taskIDs[1] {
		t.Fatal("demo accounts received the same task")
	}
	var projectID string
	check(app.db.QueryRowContext(ctx, `SELECT id FROM demoprojects`).Scan(&projectID))

	send(sessions[0], http.MethodPost, dataRoute+"/reset", language, http.StatusForbidden, nil)
	send(admin, http.MethodPost, dataRoute+"/reset", language, http.StatusOK, nil)
	waitReady("reset")
	for i, visitor := range visitors {
		id := assertTasks(sessions[i], visitor.title, visitor.state)
		if id == taskIDs[0] || id == taskIDs[1] {
			t.Fatalf("reset reused a task from the previous dataset for %s", visitor.username)
		}
	}
	var projects, tasks, previousRows int
	check(app.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM demoprojects), (SELECT COUNT(*) FROM demotasks),
		(SELECT COUNT(*) FROM demoprojects WHERE id=?) + (SELECT COUNT(*) FROM demotasks WHERE id IN (?,?))`,
		projectID, taskIDs[0], taskIDs[1]).Scan(&projects, &tasks, &previousRows))
	if projects != 1 || tasks != 2 || previousRows != 0 {
		t.Fatalf("reset left %d projects, %d tasks and %d rows from the previous dataset", projects, tasks, previousRows)
	}

	send(admin, http.MethodPost, dataRoute+"/clear", "", http.StatusOK, nil)
	assertEmpty()
	for i, visitor := range visitors {
		send(nil, http.MethodPost, accountRoute+visitor.username+"/signIn", "", http.StatusNotFound, nil)
		send(sessions[i], http.MethodGet, taskRoute, "", http.StatusUnauthorized, nil)
	}
	var retired, tracked, datasets, permissionSets, assignments, liveSessions int
	var adminActive bool
	check(app.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM demoprojects), (SELECT COUNT(*) FROM demotasks),
		(SELECT COUNT(*) FROM demo_mode_records WHERE dataset_id='project-demo'),
		(SELECT COUNT(*) FROM demo_mode_datasets WHERE id='project-demo'),
		(SELECT COUNT(*) FROM "user" WHERE username IN ('demo_alex','demo_sam') AND disabled_at IS NOT NULL AND deleted_at IS NULL),
		(SELECT COUNT(*) FROM authorization_permission_sets WHERE "key"='demo.members'),
		(SELECT COUNT(*) FROM authorization_permission_set_assignments WHERE permission_set_key='demo.members'),
		(SELECT COUNT(*) FROM "session" s JOIN "user" u ON u.id=s.user_id WHERE u.username IN ('demo_alex','demo_sam')),
		EXISTS(SELECT 1 FROM "user" WHERE username='testroot' AND disabled_at IS NULL AND deleted_at IS NULL)`).
		Scan(&projects, &tasks, &tracked, &datasets, &retired, &permissionSets, &assignments, &liveSessions, &adminActive))
	if projects != 0 || tasks != 0 || tracked != 0 || datasets != 0 {
		t.Fatalf("clear left %d projects, %d tasks, %d tracked records and %d dataset rows", projects, tasks, tracked, datasets)
	}
	if retired != 2 || permissionSets != 0 || assignments != 0 || liveSessions != 0 || !adminActive {
		t.Fatalf("clear retired %d demo users and left %d permission sets, %d assignments and %d demo sessions (admin active: %t)", retired, permissionSets, assignments, liveSessions, adminActive)
	}

	closeErr := app.Close()
	app = nil
	check(closeErr)
	app, err = Start(ctx, load(`{`+deployment+`}`))
	if err == nil || !strings.Contains(err.Error(), "pluginDemoDataset") {
		t.Fatal("startup did not reject the sample dataset without pluginDemoDataset")
	}
}
