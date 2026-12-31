package submission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/database"
)

func TestRollbackAndConcurrentReplay(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "receipts.sqlite")+"?_pragma=busy_timeout(2000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE mutation_receipts(id TEXT PRIMARY KEY,digest TEXT,result TEXT,expires_at TEXT);
		CREATE TABLE changes(value INTEGER);`); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
	input := map[string]any{"name": "member", "roles": []string{"one", "two"}}
	write := func(tx *sql.Tx) (int64, error) {
		result, err := tx.Exec(`INSERT INTO changes VALUES (1)`)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}
	failed := errors.New("business operation refused")
	_, _, err = Execute(context.Background(), db, key, "app:owner", "POST /users", input, nil, func(tx *sql.Tx) (int64, error) {
		if _, err := write(tx); err != nil {
			return 0, err
		}
		return 0, failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("business operation error = %v", err)
	}

	type result struct {
		id     int64
		replay bool
		err    error
	}
	outcomes := make(chan result, 2)
	for range 2 {
		go func() {
			id, replay, err := Execute(context.Background(), db, key, "app:owner", "POST /users", input, nil, write)
			outcomes <- result{id, replay, err}
		}()
	}
	first, second := <-outcomes, <-outcomes
	if first.err != nil || second.err != nil || first.replay == second.replay || first.id != second.id || first.id != 1 {
		t.Fatalf("operations did not share one committed result: %+v / %+v", first, second)
	}
	var changes int
	if err := db.QueryRow(`SELECT count(*) FROM changes`).Scan(&changes); err != nil || changes != 1 {
		t.Fatalf("persisted changes = %d, query error = %v", changes, err)
	}
	_, _, err = Execute(context.Background(), db, key, "app:owner", "POST /users", map[string]any{"name": "other"}, nil, write)
	requireRefusal(t, err, 409, "OPERATION_CONFLICT")
	_, _, err = Execute(context.Background(), db, key, "app:owner", "POST /users", input, func(_ int64) error { return failed }, write)
	if !errors.Is(err, failed) {
		t.Fatalf("replay bypassed current authorization: %v", err)
	}
}

func TestReceiptTypeScriptInterop(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres", "mysql", "mariadb"} {
		t.Run(dialect, func(t *testing.T) {
			db := openReceiptTestDB(t, dialect)
			db.SetMaxOpenConns(1)
			table := `CREATE TEMPORARY TABLE mutation_receipts (
				id VARCHAR(64) PRIMARY KEY, digest VARCHAR(64) NOT NULL, result JSON, expires_at `
			switch dialect {
			case "sqlite":
				table += "TEXT"
			case "postgres":
				table += "TIMESTAMP(3)"
			default:
				table += "DATETIME(3)"
			}
			if _, err := db.Exec(table + ")"); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			const principal, operation = "app:owner", "POST /interop"
			// Captured from the original app's mutationDigest and result serializer.
			const fingerprint = "e0669f9ddb69eea591d66bdb955d970c7319072d888fe4f1c35e0c08c1efbd24"
			input := json.RawMessage(`{"settings":{"value":3.00,"10":"ten","2":"two","text":"<>&\u2028"},"key":"interop"}`)
			type response struct {
				ID string `json:"id"`
			}
			authorized := 0
			for _, encoded := range []string{`"{\"id\":\"original\"}"`, `{"id":"original"}`} {
				key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
				id, err := Digest([]string{principal, operation, key})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO mutation_receipts (id, digest, result, expires_at) VALUES (?, ?, ?, ?)`, id, fingerprint, encoded, date(db, time.Now().Add(time.Hour))); err != nil {
					t.Fatal(err)
				}
				data, replayed, err := Execute(ctx, db, key, principal, operation, input, func(data response) error {
					if data.ID != "original" {
						t.Fatalf("authorization received %+v", data)
					}
					authorized++
					return nil
				}, func(*sql.Tx) (response, error) {
					return response{}, errors.New("replay executed a new write")
				})
				if err != nil || !replayed || data.ID != "original" {
					t.Fatalf("replay of %s = %+v, replayed %t, err %v", encoded, data, replayed, err)
				}
			}
			if authorized != 2 {
				t.Fatalf("authorization ran %d times", authorized)
			}
			key := fmt.Sprintf("%d.%s", time.Now().UnixMilli(), uuid.NewString())
			data, replayed, err := Execute(ctx, db, key, principal, operation, input, nil, func(*sql.Tx) (response, error) {
				return response{ID: "new"}, nil
			})
			if err != nil || replayed || data.ID != "new" {
				t.Fatalf("new operation = %+v, replayed %t, err %v", data, replayed, err)
			}
			id, err := Digest([]string{principal, operation, key})
			if err != nil {
				t.Fatal(err)
			}
			var raw, storedDigest string
			if err := db.QueryRow(`SELECT result, digest FROM mutation_receipts WHERE id = ?`, id).Scan(&raw, &storedDigest); err != nil {
				t.Fatal(err)
			}
			var text string
			if err := json.Unmarshal([]byte(raw), &text); err != nil || text != `{"id":"new"}` || storedDigest != fingerprint {
				t.Fatalf("stored result = %s, digest = %s, err %v", raw, storedDigest, err)
			}
		})
	}
}

func openReceiptTestDB(t *testing.T, dialect string) *sql.DB {
	t.Helper()
	options := map[string]any{"dialect": dialect}
	switch dialect {
	case "sqlite":
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "receipts.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	case "postgres":
		host := os.Getenv("NB_DATABASE_TEST_PG_HOST")
		if host == "" {
			t.Skip("requires isolated PostgreSQL")
		}
		port := 5432
		if configured := os.Getenv("NB_DATABASE_TEST_PG_PORT"); configured != "" {
			var err error
			port, err = strconv.Atoi(configured)
			if err != nil {
				t.Fatal("invalid test PostgreSQL port")
			}
		}
		options["host"], options["port"], options["database"] = host, port, "postgres"
		options["username"], options["password"] = os.Getenv("NB_DATABASE_TEST_PG_USERNAME"), os.Getenv("NB_DATABASE_TEST_PG_PASSWORD")
	default:
		path := os.Getenv("NB_SUBMISSION_TEST_" + strings.ToUpper(dialect) + "_DSN_FILE")
		if path == "" {
			t.Skip("requires an isolated local database")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal("could not read private test DSN")
		}
		dsn, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
		if err != nil || dsn.Net != "unix" {
			t.Fatal("expected a local database DSN with a Unix socket")
		}
		options["socketPath"], options["database"] = dsn.Addr, dsn.DBName
		options["username"], options["password"] = dsn.User, dsn.Passwd
	}
	manager, err := database.NewManager(config.Database{Name: "test", Connections: map[string]map[string]any{"test": options}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	db, err := manager.Open(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestInvalidReceiptKeyUsesAppDomain(t *testing.T) {
	for _, tc := range []struct {
		key    string
		reason string
	}{
		{"invalid", "INVALID_OPERATION_KEY"},
		{fmt.Sprintf("%d.%s", time.Now().Add(2*time.Minute).UnixMilli(), uuid.NewString()), "OPERATION_CLOCK_SKEW"},
		{fmt.Sprintf("%d.%s", time.Now().Add(-25*time.Hour).UnixMilli(), uuid.NewString()), "OPERATION_EXPIRED"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			_, _, err := Execute[int](t.Context(), nil, tc.key, "owner", "POST /interop", nil, nil, nil)
			requireRefusal(t, err, 400, tc.reason)
		})
	}
}

func requireRefusal(t *testing.T, err error, status int, reason string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an application error")
	}
	payload := apierror.ToError(err).Payload("")
	if payload.Code != status || payload.Reason != reason || payload.Domain != "app" {
		t.Fatalf("unexpected refusal: %+v", payload)
	}
}
