package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestMySQLBackupRoundTrip(t *testing.T) {
	dsnFile := os.Getenv("NB_BACKUP_TEST_MYSQL_DSN_FILE")
	if dsnFile == "" {
		t.Skip("set NB_BACKUP_TEST_MYSQL_DSN_FILE to a disposable local server's administrative socket DSN file")
	}
	raw, err := os.ReadFile(dsnFile)
	if err != nil {
		t.Fatal("could not read fixture DSN")
	}
	fixture, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || fixture.Net != "unix" || !filepath.IsAbs(fixture.Addr) {
		t.Fatal("expected a local Unix socket fixture DSN")
	}
	fixture.DBName = ""
	connector, err := mysql.NewConnector(fixture)
	if err != nil {
		t.Fatal("invalid MySQL fixture configuration")
	}
	admin := sql.OpenDB(connector)
	defer admin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := "nb_backup_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+mysqlQuote(schema)+" CHARACTER SET utf8mb4"); err != nil {
		t.Fatal("could not create the private backup fixture schema")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP DATABASE "+mysqlQuote(schema)); err != nil {
			t.Error("could not drop the private backup fixture schema")
		}
	}()
	migration := Migration{"fixture", "migration", "fixture-checksum"}
	c := Connection{Name: "main", Dialect: "mysql", Database: schema, SocketPath: fixture.Addr, Username: fixture.User, Password: fixture.Passwd,
		MigrationCatalog: func(context.Context) ([]Migration, error) { return []Migration{migration}, nil },
		FileReferences:   []FileReferenceSource{{Table: "uploads", KeyColumn: "object", Disk: "remote", KeyPrefix: "uploads"}},
	}
	setup := func(statements ...string) {
		t.Helper()
		db, err := mysqlDB(c)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, statement := range statements {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("fixture statement failed: %v", err)
			}
		}
	}
	setup(
		"CREATE TABLE __nocobase_migrations (id INT PRIMARY KEY, package_name VARCHAR(20), name VARCHAR(20), checksum VARCHAR(40))",
		"INSERT INTO __nocobase_migrations VALUES (1,'fixture','migration','fixture-checksum')",
		"CREATE TABLE items (id INT PRIMARY KEY, `disk` VARCHAR(20), `key` VARCHAR(100), data BLOB)",
		"INSERT INTO items VALUES (1,'remote','nested/é''photo',X'000AFF')",
		"CREATE TABLE uploads (`object` VARCHAR(100))",
		"INSERT INTO uploads VALUES ('remote-file')",
		"CREATE VIEW saved_view AS SELECT id FROM items",
		"CREATE TRIGGER items_bi BEFORE INSERT ON items FOR EACH ROW SET NEW.id = ABS(NEW.id)",
		"CREATE PROCEDURE saved_procedure() SELECT 1",
		"CREATE EVENT saved_event ON SCHEDULE AT CURRENT_TIMESTAMP + INTERVAL 1 DAY DO SELECT 1",
		"CREATE TABLE legacy (id INT) ENGINE=MyISAM",
	)
	work := t.TempDir()
	file := filepath.Join(work, "roundtrip.tar.gz")
	tools := Tools{}
	if bin := os.Getenv("NB_BACKUP_TEST_MYSQL_BIN"); bin != "" {
		tools = Tools{MysqlDump: filepath.Join(bin, "mysqldump"), Mysql: filepath.Join(bin, "mysql"), MariadbDump: filepath.Join(bin, "mariadb-dump"), Mariadb: filepath.Join(bin, "mariadb")}
	}
	target := Target{AppName: "mysql-fixture", AppVersion: "1.0.0", Connections: []Connection{c},
		Disks: []Disk{{Name: "remote", Driver: "s3", Bucket: "fixture"}}, Tools: tools,
		WithStoppedApp: func(ctx context.Context, operation func() error) error {
			return guardStopped(ctx, work, nil, []Connection{c}, operation)
		},
		RemoteFileExists: func(_ context.Context, ref FileReference) (bool, error) { return ref.Key != "uploads/remote-file", nil },
	}
	_, err = Create(ctx, target, CreateOptions{Output: file})
	expectBackupError(t, err, "BACKUP_NON_TRANSACTIONAL_TABLES")
	created, err := Create(ctx, target, CreateOptions{Output: file, Offline: true})
	if err != nil {
		t.Fatalf("offline create: %v", err)
	}
	saved := created.Manifest.Connections[0]
	if saved.Dialect != "mysql" || saved.Server.LowerCaseTableNames == nil || !reflect.DeepEqual(saved.Migrations.History, []Migration{migration}) {
		t.Fatalf("unexpected connection manifest: %+v", saved)
	}
	if created.Manifest.Disks[0].Mode != "reference" {
		t.Fatal("object storage should be recorded by reference")
	}
	verified, err := Verify(ctx, file, VerifyOptions{Target: &target})
	if err != nil || !verified.OK {
		t.Fatalf("verify failed: %+v %v", verified.Problems, err)
	}
	setup("UPDATE items SET data = X'01'", "CREATE TABLE later (id INT)", "CREATE VIEW later_view AS SELECT id FROM later", "CREATE PROCEDURE later_procedure() SELECT 2", "CREATE EVENT later_event ON SCHEDULE AT CURRENT_TIMESTAMP + INTERVAL 1 DAY DO SELECT 2")
	if saved.Server.Type == "mariadb" {
		setup("CREATE SEQUENCE later_sequence")
	}
	busy, err := mysqlDB(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := busy.PingContext(ctx); err != nil {
		busy.Close()
		t.Fatal(err)
	}
	_, err = Restore(ctx, file, target, RestoreOptions{})
	busy.Close()
	expectBackupError(t, err, "RESTORE_APP_RUNNING")
	failedTarget := target
	failedTarget.RemoteFileExists = func(context.Context, FileReference) (bool, error) {
		return false, errors.New("reference check unavailable")
	}
	if _, err := Restore(ctx, file, failedTarget, RestoreOptions{}); err == nil {
		t.Fatal("restore succeeded despite a failed reference check")
	}
	previous, err := mysqlDB(c)
	if err != nil {
		t.Fatal(err)
	}
	var previousData string
	err = previous.QueryRowContext(ctx, "SELECT HEX(data) FROM items WHERE id=1").Scan(&previousData)
	previous.Close()
	if err != nil || previousData != "01" {
		t.Fatalf("rollback restored %q instead of the pre-restore contents (%v)", previousData, err)
	}
	restored, err := Restore(ctx, file, target, RestoreOptions{})
	if err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	if !reflect.DeepEqual(restored.MissingFiles, []FileReference{{Disk: "remote", Key: "uploads/remote-file"}}) {
		t.Fatalf("unexpected missing references %+v", restored.MissingFiles)
	}
	db, err := mysqlDB(c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var data, key string
	if err := db.QueryRowContext(ctx, "SELECT HEX(data), `key` FROM items WHERE id=1").Scan(&data, &key); err != nil || data != "000AFF" || key != "nested/é'photo" {
		t.Fatalf("restored row = %q %q (%v)", data, key, err)
	}
	var views, routines, events, triggers, extras int
	err = db.QueryRowContext(ctx, `SELECT
  (SELECT COUNT(*) FROM information_schema.views WHERE table_schema = DATABASE() AND table_name='saved_view'),
  (SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = DATABASE() AND routine_name='saved_procedure'),
  (SELECT COUNT(*) FROM information_schema.events WHERE event_schema = DATABASE() AND event_name='saved_event'),
  (SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema = DATABASE() AND trigger_name='items_bi'),
  (SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name LIKE 'later%') +
  (SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = DATABASE() AND routine_name LIKE 'later%') +
  (SELECT COUNT(*) FROM information_schema.events WHERE event_schema = DATABASE() AND event_name LIKE 'later%')`).Scan(&views, &routines, &events, &triggers, &extras)
	if err != nil || views != 1 || routines != 1 || events != 1 || triggers != 1 || extras != 0 {
		t.Fatalf("restored objects views=%d routines=%d events=%d triggers=%d extras=%d (%v)", views, routines, events, triggers, extras, err)
	}
}

func TestMySQLDumpFileReferences(t *testing.T) {
	dump := "-- Table structure for table `a``b`\r\nCREATE TABLE `a``b` (\r\n  `disk` varchar(20),\r\n  `key` varchar(50),\r\n  `unrelated` longblob\r\n);\r\n-- Dumping data for table `a``b`\r\n" +
		"INSERT INTO `a``b` (`unrelated`, `key`, `disk`) VALUES (_binary '\\0\\Z\\\\','é''s','cloud'),\r\n(0xFF,_utf8mb4 0x66696C65,'local'),(NULL,NULL,'cloud');\r\nUNLOCK TABLES;\r\n-- Dump completed on 2026-12-27  1:02:03\r\n"
	file := filepath.Join(t.TempDir(), "snapshot.sql")
	if err := os.WriteFile(file, []byte(dump), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyMySQLDump(file); err != nil {
		t.Fatal(err)
	}
	var result dbSnapshot
	if err := collectMySQLDump(t.Context(), Connection{Database: "fixture"}, file, &result); err != nil {
		t.Fatal(err)
	}
	want := []FileReference{{Disk: "cloud", Key: "é's"}, {Disk: "local", Key: "file"}}
	if !reflect.DeepEqual(result.references, want) {
		t.Fatalf("references = %+v", result.references)
	}
	if err := os.WriteFile(file, []byte(strings.Split(dump, "-- Dump completed")[0]), 0600); err != nil {
		t.Fatal(err)
	}
	expectBackupError(t, verifyMySQLDump(file), "BACKUP_MYSQL_INCOMPLETE")
}
