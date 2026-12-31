package apphost

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"nocobase.local/server/internal/foundation"
	"nocobase.local/server/internal/serverplugins"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "runtime-child" {
		if err := RunChild(context.Background(), os.Stdin, os.NewFile(3, "parent-ready")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestManagedNativeRevisionSwitchAndRestore(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		testManagedNativeRevisionSwitchAndRestore(t, "")
	})
	t.Run("PostgreSQL", func(t *testing.T) {
		dsn := os.Getenv("NOCOBASE_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("set NOCOBASE_TEST_POSTGRES_DSN to a maintenance database with permission to create databases")
		}
		testManagedNativeRevisionSwitchAndRestore(t, dsn)
	})
}

func managedHostFixtures(t *testing.T) (Config, func(string, string) Artifact) {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"APP_REVISIONS_DIR", "APP_VOLUMES_DIR", "APP_HOST_CONTROL_DIR", "APP_HOST_CONTROL_SOCKET", "APP_HOST_ARTIFACT_LOCATION"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	t.Setenv("APP_HOST_ARTIFACT_DRIVER", "fs")
	configFile := filepath.Join(root, "host.yml")
	if err := atomicWrite(configFile, []byte("{}\n")); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root, configFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.EvictionInterval = "managed", 0
	writeRelease := func(version, html string) Artifact {
		t.Helper()
		stage := t.TempDir()
		fixture := map[string][]byte{
			"dist/client/index.html":     []byte("<!doctype html><html><head></head><body>" + html + "</body></html>"),
			"dist/client/assets/site.js": []byte("/* " + html + " */"),
			"dist/package.json":          []byte(`{"name":"native-host-test","version":"` + version + `","nocobase":{"builtAt":"2026-01-01T00:00:00Z"}}`),
			"dist/config-manifest.json":  []byte(`{}`),
		}
		for target, source := range map[string]string{"dist/runtime/agents-access.ts": "../../../../plugins/app-plugin-agents/shared/access.ts"} {
			data, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			fixture[target] = data
		}
		for name, content := range fixture {
			if err := atomicWrite(filepath.Join(stage, name), content); err != nil {
				t.Fatal(err)
			}
		}
		if err := foundation.PackageDistribution("../../../../..", filepath.Join(stage, "dist")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Join(stage, "dist"), "openapi.json"), []byte(`{"paths":{}}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := serverplugins.Package(t.Context(), "../../../../..", filepath.Join(stage, "dist")); err != nil {
			t.Fatal(err)
		}
		key := version + ".tar.gz"
		var compressed bytes.Buffer
		gzipper := gzip.NewWriter(&compressed)
		tarball := tar.NewWriter(gzipper)
		if err := tarball.AddFS(os.DirFS(stage)); err != nil {
			t.Fatal(err)
		}
		if err := tarball.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gzipper.Close(); err != nil {
			t.Fatal(err)
		}
		if err := atomicWrite(filepath.Join(cfg.Artifact.Location, key), compressed.Bytes()); err != nil {
			t.Fatal(err)
		}
		return Artifact{Key: key, Version: version, Checksum: contentHash(compressed.Bytes())}
	}
	return cfg, writeRelease
}

func testManagedNativeRevisionSwitchAndRestore(t *testing.T, postgresDSN string) {
	cfg, writeRelease := managedHostFixtures(t)
	old, next := writeRelease("1.0.0", "previous revision"), writeRelease("2.0.0", "next revision")
	alphaScope, betaScope := &Scope{ID: "alpha-scope"}, &Scope{ID: "beta-scope"}
	alphaArtifact, betaArtifact := old, old
	alphaArtifact.AppID, betaArtifact.AppID = "alpha", "beta"
	const auth = `auth: {secret: '0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ'}`
	adminConfig := func(username string) string {
		return fmt.Sprintf("%s\nusers: {initialAdmin: {username: %s, email: %s@example.test, password: 'scratch-app-host-password'}}\n", auth, username, username)
	}
	content := adminConfig("smoke")
	betaContent := content
	var alphaDB, betaDB *pgx.ConnConfig
	if postgresDSN != "" {
		alphaDB, betaDB = managedHostPostgresDatabases(t, postgresDSN)
		content = adminConfig("alphaadmin") + managedHostPostgresConfig(t, alphaDB)
		betaContent = adminConfig("betaadmin") + managedHostPostgresConfig(t, betaDB)
	}
	alpha := Deployment{ID: "alpha-1", AppID: "alpha", Artifact: alphaArtifact, DesiredState: "running", Activation: "lazy", BasePath: "/workspace/alpha", Config: &FileConfig{Provider: "file", Content: &content, Revision: "1"}}
	beta := Deployment{ID: "beta-1", AppID: "beta", Artifact: betaArtifact, DesiredState: "running", Activation: "lazy", Hostname: "beta.test", Backend: Process, Config: &FileConfig{Provider: "file", Content: &betaContent, Revision: "1"}}
	set := func(rev int64, scope *Scope, spec Deployment) DeploymentSet {
		return DeploymentSet{Revision: rev, Scope: scope, Deployments: []Deployment{spec}}
	}
	open := func() *Host {
		t.Helper()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		h, err := New(cfg, Options{Executable: executable})
		if err != nil {
			t.Fatal(err)
		}
		if err = h.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := h.Close(); err != nil {
				t.Error(err)
			}
		})
		return h
	}
	h := open()
	apply := func(h *Host, d DeploymentSet, restore bool) {
		t.Helper()
		result, err := h.ApplySet(t.Context(), d, restore)
		if err != nil || !result.Accepted {
			t.Fatalf("apply returned %+v, %v", result, err)
		}
	}
	request := func(h *Host, url string, status int, match string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, url, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || !strings.Contains(w.Body.String(), match) {
			t.Fatalf("%s: want %d with %q, got %d %s", url, status, match, w.Code, w.Body.String())
		}
	}
	assertRuntime := func(h *Host, id, endpoint, version string) {
		t.Helper()
		status := h.appStatus(id)
		if status.App == nil || status.Lifecycle.State != "running" || status.App.Endpoint.Kind != endpoint || status.App.DesiredVersion != version {
			t.Fatalf("unexpected %s runtime: %+v", id, status)
		}
	}
	assertFailedSwitch := func(h *Host, id, endpoint string) {
		t.Helper()
		assertRuntime(h, id, endpoint, old.Version)
		if h.appStatus(id).Lifecycle.LastFailure == nil {
			t.Fatalf("failed revision was not reported for %s", id)
		}
	}
	signIn := func(h *Host, url, username string) []*http.Cookie {
		t.Helper()
		credentials := fmt.Sprintf(`{"username":%q,"password":"scratch-app-host-password"}`, username)
		r := httptest.NewRequest(http.MethodPost, url+"api/auth/sign-in/username", strings.NewReader(credentials))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", r.URL.Scheme+"://"+r.URL.Host)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		cookies := w.Result().Cookies()
		if w.Code != http.StatusOK || len(cookies) == 0 {
			t.Fatalf("sign-in through %s for %s returned %d without a usable session", url, username, w.Code)
		}
		return cookies
	}
	assertSession := func(h *Host, url, username string, cookies []*http.Cookie) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, url+"api/auth/get-session", nil)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var session struct{ User struct{ Username string } }
		if err := json.Unmarshal(w.Body.Bytes(), &session); w.Code != http.StatusOK || err != nil || session.User.Username != username {
			t.Fatalf("expected persisted session for %s through %s, got HTTP %d and user %q", username, url, w.Code, session.User.Username)
		}
	}
	const alphaURL, betaURL = "http://localhost/workspace/alpha/", "http://beta.test/"
	apply(h, set(1, alphaScope, alpha), false)
	apply(h, set(1, betaScope, beta), false)
	request(h, alphaURL+"assets/site.js", 200, "previous revision")
	if h.appStatus("alpha").App != nil {
		t.Fatal("static request started alpha")
	}
	if alphaDB != nil {
		request(h, betaURL+"assets/site.js", 200, "previous revision")
		if h.appStatus("beta").App != nil {
			t.Fatal("static request started beta")
		}
	}
	request(h, alphaURL, 200, "previous revision")
	request(h, betaURL, 200, "previous revision")
	var alphaSession, betaSession []*http.Cookie
	if alphaDB == nil {
		for _, id := range []string{"alpha", "beta"} {
			if !regular(filepath.Join(cfg.VolumesDir, id, "storage", "database.sqlite")) {
				t.Fatalf("no app-local database for %s", id)
			}
		}
	} else {
		assertRuntime(h, "alpha", "in-process", old.Version)
		assertRuntime(h, "beta", "local-http", old.Version)
		alphaSession = signIn(h, alphaURL, "alphaadmin")
		betaSession = signIn(h, betaURL, "betaadmin")
		for _, id := range []string{"alpha", "beta"} {
			if regular(filepath.Join(cfg.VolumesDir, id, "storage", "database.sqlite")) {
				t.Fatalf("PostgreSQL app %s created a SQLite database", id)
			}
		}
		for _, fixture := range []struct {
			db    *pgx.ConnConfig
			admin string
		}{{alphaDB, "alphaadmin"}, {betaDB, "betaadmin"}} {
			withManagedHostPostgres(t, fixture.db, func(db *pgx.Conn) {
				var count int
				if err := db.QueryRow(t.Context(), `SELECT COUNT(*) FROM "user" WHERE username IN ('alphaadmin', 'betaadmin') HAVING COUNT(*) FILTER (WHERE username = $1) = 1`, fixture.admin).Scan(&count); err != nil || count != 1 {
					t.Fatalf("expected only %s in its PostgreSQL database, got %d, %v", fixture.admin, count, err)
				}
				if _, err := db.Exec(t.Context(), `CREATE TABLE host_backup_probe (value text NOT NULL)`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(t.Context(), `INSERT INTO host_backup_probe VALUES ($1)`, fixture.admin); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	alpha2 := alpha
	alpha2.Artifact = next
	alpha2.Artifact.AppID = "alpha"
	alpha2.ID = "alpha-2"
	alpha2.DormantAfter = 50
	invalid := alpha2
	invalidSQL := `database: {default: main, connections: {main: {dialect: invalid}}}`
	if alphaDB != nil {
		missing := alphaDB.Copy()
		missing.Database += "_missing"
		invalidSQL = adminConfig("alphaadmin") + managedHostPostgresConfig(t, missing)
	}
	invalid.Config = &FileConfig{Provider: "file", Content: &invalidSQL, Revision: "2"}
	if alphaDB != nil {
		invalid.Config.Revision = alpha.Config.Revision
	}
	invalid.Activation = "eager"
	apply(h, set(2, alphaScope, invalid), false)
	request(h, alphaURL, 200, "previous revision")
	betaCurrent, betaRevision := beta, int64(1)
	if alphaDB != nil {
		assertFailedSwitch(h, "alpha", "in-process")
		assertSession(h, alphaURL, "alphaadmin", alphaSession)
		signIn(h, alphaURL, "alphaadmin")
		missing := betaDB.Copy()
		missing.Database += "_missing"
		brokenConfig := adminConfig("betaadmin") + managedHostPostgresConfig(t, missing)
		betaCurrent.ID, betaCurrent.Artifact, betaCurrent.Activation = "beta-2", next, "eager"
		betaCurrent.Artifact.AppID = "beta"
		broken := betaCurrent
		broken.Config = &FileConfig{Provider: "file", Content: &brokenConfig, Revision: beta.Config.Revision}
		apply(h, set(2, betaScope, broken), false)
		assertFailedSwitch(h, "beta", "local-http")
		request(h, betaURL, 200, "previous revision")
		assertSession(h, betaURL, "betaadmin", betaSession)
		signIn(h, betaURL, "betaadmin")
		betaRevision = 3
		apply(h, set(betaRevision, betaScope, betaCurrent), false)
		assertRuntime(h, "beta", "local-http", next.Version)
	}
	apply(h, set(3, alphaScope, alpha2), false)
	request(h, "http://localhost/workspace/alpha/", 200, "next revision")
	if result, err := h.ApplySet(t.Context(), set(3, alphaScope, alpha2), false); err != nil || result.Accepted {
		t.Fatalf("replayed deployment set returned %+v, %v", result, err)
	}
	h.evictIdle(time.Now().Add(time.Second))
	if status := h.appStatus("alpha"); status.Lifecycle.State != "dormant" {
		t.Fatalf("idle alpha status %+v", status)
	}
	if _, err := os.Stat(filepath.Join(cfg.RevisionsDir, "alpha", alpha2.Artifact.Checksum)); !os.IsNotExist(err) {
		t.Fatalf("dormancy left expanded revision, got %v", err)
	}
	request(h, "http://localhost/workspace/alpha/assets/site.js", 200, "next revision")
	if status := h.appStatus("alpha"); status.App != nil || status.Lifecycle.State != "stopped" {
		t.Fatalf("materializing assets started alpha: %+v", status)
	}
	request(h, "http://localhost/workspace/alpha/", 200, "next revision")
	betaHTML := "previous revision"
	if alphaDB != nil {
		betaHTML = "next revision"
	}
	request(h, betaURL, 200, betaHTML)
	request(h, "http://localhost/__apps", 404, "Not found")
	published := content + "\nclient: {app: {title: host-published}}\n"
	if result, err := h.PublishConfig(t.Context(), "alpha", published, PublishOptions{Mode: "live-only", Revision: "2"}); err != nil || result.Reason != "CONFIG_REQUIRES_RESTART" {
		t.Fatalf("live-only publish returned %+v, %v", result, err)
	}
	if result, err := h.PublishConfig(t.Context(), "alpha", published, PublishOptions{Revision: "2"}); err != nil || !result.OK || !result.Restarted {
		t.Fatalf("native publish returned %+v, %v", result, err)
	}
	request(h, alphaURL, 200, "host-published")
	const betaTitle = "process-published"
	if alphaDB != nil {
		betaPublished := betaContent + "\nclient: {app: {title: " + betaTitle + "}}\n"
		if result, err := h.PublishConfig(t.Context(), "beta", betaPublished, PublishOptions{Revision: "2"}); err != nil || !result.OK || !result.Restarted {
			t.Fatalf("process publish returned %+v, %v", result, err)
		}
		request(h, betaURL, 200, betaTitle)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(cfg.Artifact.Location); err != nil {
		t.Fatal(err)
	}
	recovered := open()
	apply(recovered, set(3, alphaScope, alpha2), true)
	apply(recovered, set(betaRevision, betaScope, betaCurrent), true)
	if alphaDB != nil {
		assertRuntime(recovered, "beta", "local-http", next.Version)
		if status := recovered.appStatus("alpha"); status.Lifecycle.State != "stopped" {
			t.Fatalf("lazy alpha started before a request: %+v", status)
		}
	}
	request(recovered, alphaURL, 200, "next revision")
	request(recovered, alphaURL, 200, "host-published")
	request(recovered, betaURL, 200, betaHTML)
	if alphaDB != nil {
		request(recovered, betaURL, 200, betaTitle)
		assertSession(recovered, alphaURL, "alphaadmin", alphaSession)
		assertSession(recovered, betaURL, "betaadmin", betaSession)
	}
	if state := recovered.Status(StatusQuery{Scope: alphaScope.ID}); len(state.Deployments) != 1 || state.Scope == nil || state.Scope.Revision != 3 {
		t.Fatalf("unexpected scope status %+v", state)
	}
	file := filepath.Join(cfg.VolumesDir, "alpha", "storage", "uploads", "scratch.txt")
	if err := atomicWrite(file, []byte("pre-backup contents")); err != nil {
		t.Fatal(err)
	}
	filesOnly := alphaDB == nil
	if !filesOnly {
		if _, err := recovered.CreateBackup(t.Context(), "alpha", BackupOptions{OperationID: "wrong-scope-backup", Scope: betaScope}); !errors.Is(err, errNotFound) {
			t.Fatalf("unexpected cross-scope backup result: %v", err)
		}
	}
	backup, err := recovered.CreateBackup(t.Context(), "alpha", BackupOptions{OperationID: "smoke-backup", Scope: alphaScope, FilesOnly: filesOnly})
	if err != nil || !backup.Complete {
		t.Fatalf("backup returned %+v, %v", backup, err)
	}
	if !filesOnly {
		connections := backup.Manifest.Connections
		if backup.AppID != "alpha" || backup.ScopeID != alphaScope.ID || backup.ConfigRevision != "2" || backup.FilesOnly || len(connections) != 1 || connections[0].Dialect != "postgres" || connections[0].Mode != "dump" {
			t.Fatalf("unexpected scoped PostgreSQL backup: %+v", backup)
		}
		for _, db := range []*pgx.ConnConfig{alphaDB, betaDB} {
			withManagedHostPostgres(t, db, func(conn *pgx.Conn) {
				if _, err := conn.Exec(t.Context(), `UPDATE host_backup_probe SET value = 'after-backup'`); err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Exec(t.Context(), `CREATE TABLE host_after_backup (id integer)`); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	if err := atomicWrite(file, []byte("post-backup contents")); err != nil {
		t.Fatal(err)
	}
	alpha2.Config = &FileConfig{Provider: "file", Content: &published, Revision: "2"}
	restore := RestoreOptions{OperationID: "smoke-restore", Scope: alphaScope, BackupID: backup.ID, SHA256: backup.SHA256, FilesOnly: filesOnly, Deployment: alpha2}
	if !filesOnly {
		wrongScope := restore
		wrongScope.Scope = betaScope
		if _, err := recovered.RestoreBackup(t.Context(), "alpha", wrongScope); err == nil || !strings.Contains(err.Error(), "APP_OWNED_BY_OTHER_SCOPE") {
			t.Fatalf("unexpected cross-scope restore result: %v", err)
		}
	}
	result, err := recovered.RestoreBackup(t.Context(), "alpha", restore)
	if err != nil {
		t.Fatal(err)
	}
	if !filesOnly {
		connections := result.Restore.Connections
		if len(connections) != 1 || connections[0].Name != "main" || connections[0].Status != "restored" || connections[0].Problem != nil {
			t.Fatalf("unexpected PostgreSQL restore result: %+v", connections)
		}
		assertDatabase := func(db *pgx.ConnConfig, wanted string, hasNewTable bool) {
			t.Helper()
			withManagedHostPostgres(t, db, func(conn *pgx.Conn) {
				var value string
				var newTableExists bool
				err := conn.QueryRow(t.Context(), `SELECT value, to_regclass('public.host_after_backup') IS NOT NULL FROM host_backup_probe`).Scan(&value, &newTableExists)
				if err != nil || value != wanted || newTableExists != hasNewTable {
					t.Fatalf("restore isolation: value %q, new table %t, error %v", value, newTableExists, err)
				}
			})
		}
		assertDatabase(alphaDB, "alphaadmin", false)
		assertDatabase(betaDB, "after-backup", true)
		assertRuntime(recovered, "beta", "local-http", next.Version)
		request(recovered, betaURL, 200, betaTitle)
		assertSession(recovered, alphaURL, "alphaadmin", alphaSession)
		assertSession(recovered, betaURL, "betaadmin", betaSession)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "pre-backup contents" {
		t.Fatalf("restored file contains %q, %v", data, err)
	}
	request(recovered, "http://localhost/workspace/alpha/", 200, "host-published")
}

func TestManagedRestoreResumesPinnedConfiguration(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
		if dsn == "" {
			t.Skip("set STOCKPG_TEST_ADMIN_DSN for the isolated PostgreSQL fixture")
		}
		const workerEnv = "NOCOBASE_TEST_RESTORE_CHECKPOINT_REQUEST"
		const interruptedExit = 91
		type workerRequest struct {
			Host    Config
			Restore RestoreOptions
		}
		open := func(cfg Config) *Host {
			t.Helper()
			host, err := New(cfg, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if err := host.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := host.Close(); err != nil {
					t.Error(err)
				}
			})
			return host
		}
		if requestPath := os.Getenv(workerEnv); requestPath != "" {
			var request workerRequest
			if err := readJSON(requestPath, &request); err != nil {
				t.Fatal(err)
			}
			host := open(request.Host)
			ctx := restoreCheckpointContext{Context: t.Context(), checkpointReached: func() {
				op, err := host.readOperation(request.Restore.Scope.ID, request.Restore.OperationID)
				if err == nil && op.State == "running" && op.Checkpoint == "restored" {
					os.Exit(interruptedExit)
				}
			}}
			_, err := host.RestoreBackup(ctx, request.Restore.Deployment.AppID, request.Restore)
			t.Fatalf("restore returned before the interruption: %v", err)
		}

		cfg, writeRelease := managedHostFixtures(t)
		db := managedHostPostgresFactory(t, dsn)("resume")
		artifact := writeRelease("1.0.0", "restore fixture")
		artifact.AppID = "resume"
		scope := &Scope{ID: "resume-scope"}
		configBase := managedHostPostgresConfig(t, db) + "auth: {secret: '0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ'}\n" +
			fmt.Sprintf("users: {initialAdmin: {password: %q}}\n", uuid.NewString())
		configBefore := configBase + "client: {app: {title: checked-before-restore}}\n"
		configAfter := configBase + "client: {app: {title: changed-after-restore}}\n"
		root := filepath.Dir(cfg.VolumesDir)
		work := filepath.Join(root, "tmp")
		if err := os.MkdirAll(work, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", work)
		named := filepath.Join(root, "named.yml")
		if err := atomicWrite(named, []byte(configBefore)); err != nil {
			t.Fatal(err)
		}
		deployment := Deployment{ID: "named-deployment", AppID: artifact.AppID, Artifact: artifact, Scope: scope, Backend: InProcess, DesiredState: "stopped", Config: &FileConfig{Provider: "file", Path: named, Revision: "checked"}}
		host := open(cfg)
		if _, err := host.ApplyDeployment(t.Context(), deployment, true); err != nil {
			t.Fatal(err)
		}
		execSQL := func(query string, args ...any) {
			t.Helper()
			withManagedHostPostgres(t, db, func(conn *pgx.Conn) {
				if _, err := conn.Exec(t.Context(), query, args...); err != nil {
					t.Fatal(err)
				}
			})
		}
		assertValue := func(want string) {
			t.Helper()
			withManagedHostPostgres(t, db, func(conn *pgx.Conn) {
				var got string
				if err := conn.QueryRow(t.Context(), `SELECT value FROM host_restore_probe`).Scan(&got); err != nil || got != want {
					t.Fatalf("database value = %q, %v; want %q", got, err, want)
				}
			})
		}
		execSQL(`CREATE TABLE host_restore_probe (value text)`)
		execSQL(`INSERT INTO host_restore_probe VALUES ('in-backup')`)
		backup, err := host.CreateBackup(t.Context(), artifact.AppID, BackupOptions{OperationID: "named-backup", Scope: scope})
		if err != nil || !backup.Complete {
			t.Fatalf("creating PostgreSQL fixture backup: complete=%t, error=%v", backup.Complete, err)
		}
		execSQL(`UPDATE host_restore_probe SET value = 'before-first-restore'`)
		if err := host.Close(); err != nil {
			t.Fatal(err)
		}

		deployment.ID, deployment.OperationID = "named-restored", "named-restore"
		deployment.DesiredState, deployment.Activation = "running", "eager"
		request := workerRequest{Host: cfg, Restore: RestoreOptions{OperationID: deployment.OperationID, Scope: scope, BackupID: backup.ID, SHA256: backup.SHA256, Deployment: deployment}}
		payload, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		requestPath := filepath.Join(root, "restore-request.json")
		if err := atomicWrite(requestPath, payload); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		worker := exec.CommandContext(t.Context(), executable, "-test.run=^TestManagedRestoreResumesPinnedConfiguration$/^postgres$")
		worker.Env = append(os.Environ(), workerEnv+"="+requestPath)
		var exited *exec.ExitError
		if err := worker.Run(); !errors.As(err, &exited) || exited.ExitCode() != interruptedExit {
			t.Fatalf("host worker did not exit at the restored checkpoint: %v", err)
		}
		assertValue("in-backup")
		execSQL(`UPDATE host_restore_probe SET value = 'written-after-checkpoint'`)

		host = open(cfg)
		if err := host.recoverOperations(); err != nil {
			t.Fatal(err)
		}
		op, err := host.readOperation(scope.ID, request.Restore.OperationID)
		if err != nil || op.State != "interrupted" || op.Checkpoint != "restored" {
			t.Fatalf("expected interrupted restored checkpoint, got state=%q checkpoint=%q error=%v", op.State, op.Checkpoint, err)
		}
		if err := atomicWrite(named, []byte(configAfter)); err != nil {
			t.Fatal(err)
		}
		if deleted, err := host.DeleteBackup(t.Context(), artifact.AppID, backup.ID, scope); err != nil || !deleted {
			t.Fatalf("deleting fixture backup: deleted=%t, error=%v", deleted, err)
		}
		result, err := host.RestoreBackup(t.Context(), artifact.AppID, request.Restore)
		if err != nil {
			t.Fatal(err)
		}
		connections := result.Restore.Connections
		if len(connections) != 1 || connections[0].Name != "main" || connections[0].Status != "restored" {
			t.Fatalf("retry did not return the original PostgreSQL restore result: %+v", connections)
		}
		assertValue("written-after-checkpoint")
		app := host.lookup(artifact.AppID)
		if app == nil || app.runtime == nil {
			t.Fatal("retry did not start the app")
		}
		if checked, err := os.ReadFile(app.def.ConfigPath); err != nil || string(checked) != configBefore || app.spec.Config.Revision != "checked" {
			t.Fatalf("retry did not deploy the exact checked configuration and revision: %v", err)
		}
		recorder := httptest.NewRecorder()
		host.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/resume/", nil))
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "checked-before-restore") {
			t.Fatalf("running app did not serve the checked configuration: status=%d", recorder.Code)
		}
		if changed, err := os.ReadFile(named); err != nil || string(changed) != configAfter {
			t.Fatalf("retry modified the named configuration: %v", err)
		}
		restoreDir := filepath.Join(cfg.VolumesDir, artifact.AppID, "restores", scope.ID)
		if entries, err := os.ReadDir(restoreDir); err != nil || len(entries) != 0 {
			t.Fatalf("successful retry left the configuration copy behind: %v", err)
		}
	})
}

// Exit the worker at the first context check after the persisted checkpoint.
// The host cannot run deferred cleanup or update the operation before recovery.
type restoreCheckpointContext struct {
	context.Context
	checkpointReached func()
}

func (ctx restoreCheckpointContext) Err() error {
	ctx.checkpointReached()
	return ctx.Context.Err()
}

func managedHostPostgresDatabases(t *testing.T, dsn string) (*pgx.ConnConfig, *pgx.ConnConfig) {
	t.Helper()
	create := managedHostPostgresFactory(t, dsn)
	return create("alpha"), create("beta")
}

func managedHostPostgresFactory(t *testing.T, dsn string) func(string) *pgx.ConnConfig {
	t.Helper()
	admin, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return func(app string) *pgx.ConnConfig {
		t.Helper()
		cfg := admin.Config()
		cfg.Database = "nb_host_" + app + "_" + uuid.NewString()
		name := pgx.Identifier{cfg.Database}.Sanitize()
		if _, err := admin.Exec(t.Context(), "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		})
		return cfg
	}
}

func managedHostPostgresConfig(t *testing.T, cfg *pgx.ConnConfig) string {
	t.Helper()
	connection, err := json.Marshal(map[string]any{
		"dialect": "postgres", "host": cfg.Host, "port": cfg.Port, "database": cfg.Database,
		"username": cfg.User, "password": cfg.Password, "ssl": cfg.TLSConfig != nil,
	})
	if err != nil {
		t.Fatal(err)
	}
	return "database: {default: main, connections: {main: " + string(connection) + "}}\n"
}

func withManagedHostPostgres(t *testing.T, cfg *pgx.ConnConfig, run func(*pgx.Conn)) {
	t.Helper()
	db, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	run(db)
}

func TestArchiveConfinesLinksAndReservedPaths(t *testing.T) {
	for _, test := range []struct {
		name      string
		header    tar.Header
		wantError bool
	}{
		{"hard-link", tar.Header{Name: "linked.txt", Typeflag: tar.TypeLink, Linkname: "target.txt"}, false},
		{"escaping-link", tar.Header{Name: "linked.txt", Typeflag: tar.TypeLink, Linkname: "../target.txt"}, true},
		{"symlink", tar.Header{Name: "linked.txt", Typeflag: tar.TypeSymlink, Linkname: "target.txt"}, true},
		{"absolute", tar.Header{Name: "/absolute", Typeflag: tar.TypeReg}, true},
		{"reserved", tar.Header{Name: artifactMarker + "/entry", Typeflag: tar.TypeReg}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var buf bytes.Buffer
			zip := gzip.NewWriter(&buf)
			archive := tar.NewWriter(zip)
			target := tar.Header{Name: "target.txt", Typeflag: tar.TypeReg, Mode: 0600, Size: 3, ModTime: time.Now()}
			if err := archive.WriteHeader(&test.header); err != nil {
				t.Fatal(err)
			}
			if err := archive.WriteHeader(&target); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(archive, "abc"); err != nil {
				t.Fatal(err)
			}
			if err := archive.Close(); err != nil {
				t.Fatal(err)
			}
			if err := zip.Close(); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			err := extractArtifact(t.Context(), &buf, root)
			if (err != nil) != test.wantError {
				t.Fatalf("unexpected extraction result %v", err)
			}
			if !test.wantError {
				data, err := os.ReadFile(filepath.Join(root, "linked.txt"))
				if err != nil || string(data) != "abc" {
					t.Fatalf("hard link value %q, %v", data, err)
				}
			}
		})
	}
}
