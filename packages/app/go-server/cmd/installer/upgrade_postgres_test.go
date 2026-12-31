package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"nocobase.local/server/internal/installer"
	"nocobase.local/server/internal/migration"
)

func TestMain(m *testing.M) {
	// The native manager copies this executable into the install root as its launcher.
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		main()
	}
	os.Exit(m.Run())
}

func TestInstallerUpgradeRecovery(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		dist, runtime := os.Getenv("NB_EXTENSION_PG_REFERENCE_DIST"), os.Getenv("NB_INSTALLER_TEST_RUNTIME")
		dsn := os.Getenv("STOCKPG_TEST_ADMIN_DSN")
		if dist == "" || runtime == "" || dsn == "" {
			t.Skip("requires a stock distribution, Go runtime executable, and a local PostgreSQL test server")
		}
		pg, err := pgx.ParseConfig(dsn)
		if err != nil || !filepath.IsAbs(pg.Host) || pg.Database != "postgres" || len(pg.Fallbacks) != 0 {
			t.Fatal("requires a local Unix-socket PostgreSQL admin connection")
		}
		pg.RuntimeParams = nil
		admin := stdlib.OpenDB(*pg)
		t.Cleanup(func() { admin.Close() })
		database := "nb_installer_" + strings.ToLower(rand.Text())
		databaseID := pgx.Identifier{database}.Sanitize()
		if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+databaseID+" TEMPLATE template0"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "DROP DATABASE "+databaseID); err != nil {
				t.Error(err)
			}
		})
		pg.Database = database
		db := stdlib.OpenDB(*pg)
		t.Cleanup(func() { db.Close() })

		stage, root := t.TempDir(), t.TempDir()
		stagedDist := filepath.Join(stage, "dist")
		if err := os.CopyFS(stagedDist, os.DirFS(dist)); err != nil {
			t.Fatal(err)
		}
		copyRuntime(t, runtime, filepath.Join(stagedDist, "nocobase"))
		stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		oldArchive, newArchive := filepath.Join(stage, "old.tar.gz"), filepath.Join(stage, "new.tar.gz")
		if err := installer.Pack(t.Context(), stage, oldArchive, "1.0.0", stamp); err != nil {
			t.Fatal(err)
		}
		// The corrupt locale catalog is read during HTTP startup, after real repair and provision commands.
		if err := os.WriteFile(filepath.Join(stagedDist, "runtime", "server-locales.json"), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := installer.Pack(t.Context(), stage, newArchive, "1.1.0", stamp); err != nil {
			t.Fatal(err)
		}

		invoke := func(ctx context.Context, code int, command, errorCode string, args ...string) json.RawMessage {
			t.Helper()
			var out bytes.Buffer
			got := run(ctx, append([]string{command, "--dir", root, "--json"}, args...), strings.NewReader(""), &out, io.Discard, false)
			var response struct {
				OK     bool            `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  struct {
					Code    string          `json:"code"`
					Message string          `json:"message"`
					Details json.RawMessage `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || got != code || response.OK != (code == 0) || response.Error.Code != errorCode {
				t.Fatalf("%s exit=%d code=%s: %s (decode: %v)", command, got, response.Error.Code, response.Error.Message, err)
			}
			if code != 0 {
				if errorCode == "UPGRADE_ROLLED_BACK" && !strings.Contains(response.Error.Message, "these were not restored") {
					t.Fatal("recovery message omitted the external database warning")
				}
				return response.Error.Details
			}
			return response.Result
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AUTH_SECRET", rand.Text()+rand.Text())
		t.Setenv("INITIAL_ADMIN_PASSWORD", rand.Text())
		invoke(t.Context(), 0, "install", "", "--archive", oldArchive, "--dialect", "postgres", "--no-start",
			"--port", fmt.Sprint(port), "--set", "database.connections.main.host="+pg.Host,
			"--set", fmt.Sprintf("database.connections.main.port=%d", pg.Port), "--set", "database.connections.main.username="+pg.User,
			"--set", "database.connections.main.database="+database, "--set", "database.connections.main.ssl=false")
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			invoke(ctx, 0, "stop", "")
		})
		invoke(t.Context(), 0, "start", "", "--health-timeout", "15")

		var seedID int64
		var checksum string
		if err := db.QueryRowContext(t.Context(), `SELECT id, checksum FROM __nocobase_seeds WHERE status = 'executed' ORDER BY id LIMIT 1`).Scan(&seedID, &checksum); err != nil {
			t.Fatal(err)
		}
		const drift = "installer-recovery-fixture-drift"
		if _, err := db.ExecContext(t.Context(), `UPDATE __nocobase_seeds SET checksum = $1 WHERE id = $2`, drift, seedID); err != nil {
			t.Fatal(err)
		}
		readChecksum := func() string {
			t.Helper()
			var actual string
			if err := db.QueryRowContext(t.Context(), `SELECT checksum FROM __nocobase_seeds WHERE id = $1`, seedID).Scan(&actual); err != nil {
				t.Fatal(err)
			}
			return actual
		}
		status := func() (string, int) {
			t.Helper()
			var result struct {
				Current string
				Health  struct{ OK bool }
				Process installer.Process
				Pending *installer.Pending
			}
			decodeInstallerJSON(t, invoke(t.Context(), 0, "status", ""), &result)
			if result.Pending != nil || !result.Health.OK || result.Process.PID <= 0 || result.Process.Status != "online" {
				t.Fatal("expected a healthy native process with no pending operation")
			}
			return result.Current, result.Process.PID
		}
		old, oldPID := status()
		args := []string{"--archive", newArchive, "--yes", "--health-timeout", "6"}
		var preview struct{ ChecksumRepair installer.ChecksumRepair }
		decodeInstallerJSON(t, invoke(t.Context(), 2, "upgrade", "CHECKSUM_REPAIR_REQUIRED", args...), &preview)
		approval := preview.ChecksumRepair
		if approval.Token == "" || approval.Connection != "main" || len(approval.Changes) != 1 || approval.Changes[0].Kind != "seed" || approval.Changes[0].RecordedChecksum != drift || approval.Changes[0].SourceChecksum != checksum {
			t.Fatal("expected one exact seed checksum repair and its approval token")
		}
		authorized := append(args, "--repair-checksums", approval.Token)
		invoke(t.Context(), 2, "upgrade", "BACKUP_REQUIRED", authorized...)
		backups, err := os.ReadDir(filepath.Join(root, "backups"))
		if current, pid := status(); current != old || pid != oldPID || readChecksum() != drift || err != nil || len(backups) != 0 {
			t.Fatal("preflight changed the active service, database, or backups")
		}

		var recovery struct {
			From, To, Backup            string
			State                       installer.State
			Plan                        migration.Preview
			Migrations, ChecksumRepairs *int
			DatabaseRestored            *bool
		}
		decodeInstallerJSON(t, invoke(t.Context(), 3, "upgrade", "UPGRADE_ROLLED_BACK", append(authorized, "--backup-done")...), &recovery)
		if recovery.From != old || !strings.HasPrefix(recovery.To, "1.1.0_") || recovery.State.Current != old || recovery.State.Pending != nil || !recovery.State.Managed || len(recovery.State.Releases) != 1 {
			t.Fatal("recovery did not report the previous installation state")
		}
		if recovery.Plan.Pending != 0 || recovery.Plan.Connection != "main" || len(recovery.Plan.Changes) != 1 || recovery.Plan.Changes[0] != approval.Changes[0] || recovery.Migrations == nil || *recovery.Migrations != 0 || recovery.ChecksumRepairs == nil || *recovery.ChecksumRepairs != 1 || recovery.DatabaseRestored == nil || *recovery.DatabaseRestored {
			t.Fatal("recovery did not report the approved plan, attempted tasks and explicit database restore result")
		}
		manifest, err := os.ReadFile(filepath.Join(root, recovery.Backup, "manifest.json"))
		if err != nil || !strings.HasPrefix(recovery.Backup, "backups/") {
			t.Fatal("recovery did not report a usable backup reference")
		}
		var backup struct{ External []string }
		decodeInstallerJSON(t, manifest, &backup)
		if len(backup.External) != 1 || backup.External[0] != "main" {
			t.Fatal("backup did not identify the external PostgreSQL connection")
		}
		data, err := os.ReadFile(filepath.Join(root, "installer.json"))
		if err != nil {
			t.Fatal(err)
		}
		var state installer.State
		decodeInstallerJSON(t, data, &state)
		if state.Current != old || state.Pending != nil || len(state.History) != 2 {
			t.Fatal("recovery did not persist the previous release and a history entry")
		}
		history := state.History[1]
		if history.From != old || history.To != recovery.To || history.Outcome != "rolled-back" || history.Migrations != 0 || history.ChecksumRepairs != 1 || history.Backup != recovery.Backup || history.DatabaseRestored {
			t.Fatal("persisted history does not describe the failed upgrade")
		}
		linked, linkErr := os.Readlink(filepath.Join(root, "current"))
		_, targetErr := os.Stat(filepath.Join(root, "releases", recovery.To))
		log, logErr := os.ReadFile(filepath.Join(root, "logs", "app.err.log"))
		if current, pid := status(); current != old || pid == oldPID || readChecksum() != checksum || linkErr != nil || linked != filepath.Join("releases", old, "app") || !os.IsNotExist(targetErr) || logErr != nil || !bytes.Contains(log, []byte("read server locales")) {
			t.Fatal("expected target startup failure, previous service restart and repaired PostgreSQL history")
		}
	})
}

func copyRuntime(t *testing.T, source, target string) {
	t.Helper()
	in, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy runtime: %v %v", err, closeErr)
	}
}

func decodeInstallerJSON(t *testing.T, data []byte, result any) {
	t.Helper()
	if err := json.Unmarshal(data, result); err != nil {
		t.Fatal(err)
	}
}
