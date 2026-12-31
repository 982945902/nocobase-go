package backup

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostgresBackupInterop(t *testing.T) {
	original := os.Getenv("NB_BACKUP_TEST_ORIGINAL_ENTRY")
	if original == "" {
		t.Skip("set NB_BACKUP_TEST_ORIGINAL_ENTRY to the built original @nocobase/backup dist/index.js")
	}
	if !filepath.IsAbs(original) {
		t.Fatal("expected an absolute path to the built original backup module")
	}
	base, admin := postgresTestAdmin(t)
	tool := func(name string) string {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("%s is required for PostgreSQL interoperability testing: %v", name, err)
		}
		return path
	}
	node := tool("node")
	tools := Tools{PgDump: tool("pg_dump"), PgRestore: tool("pg_restore"), Psql: tool("psql")}

	for _, scope := range []struct{ name, schema string }{{"schema", "Tenant.A*"}, {"database", ""}} {
		t.Run(scope.name, func(t *testing.T) {
			for _, direction := range []string{"original-to-go", "go-to-original"} {
				t.Run(direction, func(t *testing.T) {
					base := base
					base.Name, base.Schema = "main", scope.schema
					base.MigrationSchema = scope.schema
					if base.MigrationSchema == "" {
						base.MigrationSchema = "public"
					}
					migration := Migration{PackageName: "interop", Name: "base", Checksum: strings.Repeat("a", 64)}
					base.MigrationCatalog = func(context.Context) ([]Migration, error) { return []Migration{migration}, nil }
					newTarget := func(source bool) Target {
						c := base
						c.Database = createPostgresTestDatabase(t, admin, "template0")
						root := t.TempDir()
						seedPostgresInterop(t, c, root, migration, source)
						guard := t.TempDir()
						return Target{
							AppName: "pg-interop", AppVersion: "1.0.0", Connections: []Connection{c}, Tools: tools,
							Disks: []Disk{{Name: "local", Driver: "fs", Root: root}},
							WithStoppedApp: func(ctx context.Context, op func() error) error {
								return guardStopped(ctx, guard, nil, []Connection{c}, op)
							},
						}
					}
					source, dest := newTarget(true), newTarget(false)
					work := t.TempDir()
					archive := filepath.Join(work, "backup.tar.gz")
					originalOperation := func(operation string, target Target) {
						t.Helper()
						c := target.Connections[0]
						cmd := exec.CommandContext(t.Context(), node, "testdata/postgres-original-backup.mjs",
							original, operation, c.Host, c.Username, c.Database, c.Schema, target.Disks[0].Root, archive,
							tools.PgDump, tools.PgRestore, tools.Psql, migration.PackageName, migration.Name, migration.Checksum)
						cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C"}
						if err := cmd.Run(); err != nil {
							t.Fatalf("original %s failed: %v", operation, err)
						}
					}
					if direction == "original-to-go" {
						originalOperation("create", source)
					} else if _, err := Create(t.Context(), source, CreateOptions{Output: archive, TmpDir: work, Offline: true}); err != nil {
						t.Fatalf("Go create failed: %v", err)
					}
					assertPostgresInteropDump(t, archive, work, base.Schema, tools, migration)
					if direction == "original-to-go" {
						verified, err := Verify(t.Context(), archive, VerifyOptions{Target: &dest, TmpDir: work})
						if err != nil || !verified.OK {
							t.Fatalf("Go verification failed: %v (%v)", err, verified.Problems)
						}
						result, err := Restore(t.Context(), archive, dest, RestoreOptions{TmpDir: work})
						if err != nil || len(result.Connections) != 1 || result.Connections[0].Status != "restored" || len(result.Disks) != 1 || result.Disks[0].Status != "restored" || len(result.MissingFiles) != 0 {
							t.Fatalf("Go restore did not restore the database and disk: %v", err)
						}
					} else {
						originalOperation("restore", dest)
					}
					assertPostgresInteropRestore(t, dest)
				})
			}
		})
	}
}

func assertPostgresInteropDump(t *testing.T, file, work, schema string, tools Tools, migration Migration) {
	t.Helper()
	a, err := openArchive(t.Context(), file, filepath.Join(work, "check"), "")
	if err != nil {
		t.Fatalf("reading interoperability archive: %v", err)
	}
	if len(a.manifest.Connections) != 1 || a.manifest.Connections[0].Mode != "dump" {
		t.Fatal("archive must contain one database dump")
	}
	entry := a.manifest.Connections[0]
	if entry.Server.Schema != schema || entry.Snapshot.LSN == "" || len(entry.Migrations.History) != 1 || entry.Migrations.History[0] != migration {
		t.Fatal("archive lost PostgreSQL scope, snapshot LSN, or migration history")
	}
	var toc bytes.Buffer
	if err := pgCommand(t.Context(), tools.PgRestore, "pg_restore", nil, &toc, "--list", filepath.Join(a.root, entry.Path)); err != nil {
		t.Fatalf("reading PostgreSQL dump inventory: %v", err)
	}
	if bytes.Contains(toc.Bytes(), []byte(" TABLE DATA neighbor items ")) != (schema == "") {
		t.Fatal("PostgreSQL dump did not respect the configured scope for neighboring rows")
	}
}

func openPostgresInteropDB(t *testing.T, c Connection) *sql.DB {
	t.Helper()
	db, err := postgresDB(c)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func seedPostgresInterop(t *testing.T, c Connection, disk string, migration Migration, source bool) {
	t.Helper()
	db := openPostgresInteropDB(t, c)
	defer db.Close()
	schema := quote(c.MigrationSchema)
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("seeding isolated database: %v", err)
		}
	}
	execSQL(`CREATE SCHEMA IF NOT EXISTS ` + schema + `; CREATE SCHEMA neighbor;
CREATE TABLE ` + schema + `.items (id SERIAL PRIMARY KEY, value TEXT, disk TEXT, key TEXT);
CREATE TABLE ` + schema + `.__nocobase_migrations (id SERIAL PRIMARY KEY, package_name TEXT, name TEXT, checksum TEXT);
CREATE TABLE neighbor.items (value TEXT);`)
	value, key, neighbor, sequence := "source", "saved.txt", "source neighbor", 37
	if !source {
		value, key, neighbor, sequence = "destination", "stale.txt", "destination neighbor", 99
		execSQL(`CREATE TABLE ` + schema + `.later (value TEXT); CREATE TABLE neighbor.later (value TEXT)`)
	}
	execSQL(`INSERT INTO `+schema+`.items (value, disk, key) VALUES ($1, 'local', $2)`, value, key)
	execSQL(`SELECT setval(pg_get_serial_sequence($1, 'id'), $2)`, schema+`.items`, sequence)
	execSQL(`INSERT INTO neighbor.items VALUES ($1)`, neighbor)
	execSQL(`INSERT INTO `+schema+`.__nocobase_migrations (package_name, name, checksum) VALUES ($1, $2, $3)`, migration.PackageName, migration.Name, migration.Checksum)
	if err := os.WriteFile(filepath.Join(disk, key), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertPostgresInteropRestore(t *testing.T, target Target) {
	t.Helper()
	c := target.Connections[0]
	db := openPostgresInteropDB(t, c)
	defer db.Close()
	schema := quote(c.MigrationSchema)
	var value, key, neighbor string
	var sequence int
	var later, neighborLater bool
	err := db.QueryRowContext(t.Context(), `SELECT
	(SELECT value FROM `+schema+`.items), (SELECT key FROM `+schema+`.items),
	(SELECT value FROM neighbor.items),
	nextval(pg_get_serial_sequence($1, 'id')),
	to_regclass($2) IS NOT NULL, to_regclass('neighbor.later') IS NOT NULL`,
		schema+`.items`, schema+`.later`).Scan(&value, &key, &neighbor, &sequence, &later, &neighborLater)
	if err != nil {
		t.Fatalf("querying restored database: %v", err)
	}
	if value != "source" || key != "saved.txt" || sequence != 38 || later {
		t.Fatal("restore did not recover the source row and sequence or remove the destination-only table")
	}
	if c.Schema != "" && (neighbor != "destination neighbor" || !neighborLater) {
		t.Fatal("schema restore changed the neighboring tenant")
	}
	if c.Schema == "" && (neighbor != "source neighbor" || neighborLater) {
		t.Fatal("database restore did not replace the other schema")
	}
	root := target.Disks[0].Root
	data, err := os.ReadFile(filepath.Join(root, "saved.txt"))
	if err != nil || string(data) != "source" {
		t.Fatal("restore did not recover the file referenced by the source row")
	}
	if _, err := os.Stat(filepath.Join(root, "stale.txt")); !os.IsNotExist(err) {
		t.Fatal("restore did not remove the destination-only file")
	}
}
