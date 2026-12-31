package config

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/stdlib"
	goora "github.com/sijms/go-ora/v2"

	"nocobase.local/server/internal/apierror"
)

type StoreEntry struct {
	Value  json.RawMessage
	Sealed bool
	// Envelope is populated only by LoadStoreBackup.
	Envelope string
}

type StoreSnapshot struct {
	Revision string
	Entries  map[string]StoreEntry
}

type storeReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// LoadStore reads the caller's allowlisted entries and the global revision in a single snapshot.
func LoadStore(ctx context.Context, db *sql.DB, paths []string) (StoreSnapshot, error) {
	snapshot, err := loadStore(ctx, db, paths, storeDialectOf(db))
	return snapshot, storeError(err)
}

// APIKeyAuthenticatorEnabled reads the effective setting for managed API keys.
func APIKeyAuthenticatorEnabled(ctx context.Context, db *sql.DB, cfg Config) (bool, error) {
	storedFlags := make(map[string]bool)
	for name, entry := range cfg.Auth.Authenticators {
		if entry["type"] != "api-key" {
			continue
		}
		// The managed NocoBase authenticator builds apiKey() with the same defaults for every entry.
		value, present := entry["enabled"]
		enabled := !present || value == true
		path := "auth.authenticators." + name + ".enabled"
		setting := cfg.Setting(path)
		if !cfg.StoreEnabled() || setting.Locked || setting.Source == "env" {
			if enabled {
				return true, nil
			}
			continue
		}
		storedFlags[path] = enabled
	}
	if len(storedFlags) == 0 {
		return false, nil
	}
	paths := make([]string, 0, len(storedFlags))
	for path := range storedFlags {
		paths = append(paths, path)
	}
	snapshot, err := LoadStore(ctx, db, paths)
	if err != nil {
		return false, err
	}
	for path, enabledByConfig := range storedFlags {
		entry, exists := snapshot.Entries[path]
		if !exists && enabledByConfig {
			return true, nil
		}
		var enabled bool
		if exists && !entry.Sealed && json.Unmarshal(entry.Value, &enabled) == nil && enabled {
			return true, nil
		}
	}
	return false, nil
}

type storeDialect int

const (
	storeSQLite storeDialect = iota
	storePostgres
	storeMySQL
	storeOracle
)

func storeDialectOf(db *sql.DB) storeDialect {
	switch db.Driver().(type) {
	case *stdlib.Driver:
		return storePostgres
	case mysql.MySQLDriver, *mysql.MySQLDriver:
		return storeMySQL
	case *goora.OracleDriver:
		return storeOracle
	default:
		return storeSQLite
	}
}

// LoadStoreBackup reads the entire store, including ciphertext for authorized backup and recovery.
func LoadStoreBackup(ctx context.Context, db *sql.DB) (StoreSnapshot, error) {
	snapshot, err := readStore(ctx, db, nil, storeDialectOf(db), true, true)
	return snapshot, storeError(err)
}

// LoadStoreAll reads the revision and every entry without returning sealed values.
func LoadStoreAll(ctx context.Context, db *sql.DB) (StoreSnapshot, error) {
	snapshot, err := readStore(ctx, db, nil, storeDialectOf(db), true, false)
	return snapshot, storeError(err)
}

func loadStore(ctx context.Context, db storeReader, paths []string, dialect storeDialect) (StoreSnapshot, error) {
	return readStore(ctx, db, paths, dialect, false, false)
}

func readStore(ctx context.Context, db storeReader, paths []string, dialect storeDialect, all, backup bool) (StoreSnapshot, error) {
	filter := "1 = 0"
	if all {
		filter = "1 = 1"
	}
	pathColumn := "e.path"
	valueColumn := "CAST(e.value AS TEXT)"
	if dialect == storeMySQL {
		// Preserve exact path matching on installations with case-insensitive collation.
		pathColumn = "CAST(e.path AS BINARY)"
		valueColumn = "e.value"
	} else if dialect == storeOracle {
		pathColumn = `e."path"`
	}
	args := make([]any, len(paths))
	if len(paths) > 0 {
		filter = pathColumn + " IN (?" + strings.Repeat(",?", len(paths)-1) + ")"
		for i, path := range paths {
			args[i] = path
		}
	}
	envelope, oracleEnvelope := "NULL", "NULL"
	if backup {
		envelope, oracleEnvelope = "e.sealed_value", `e."sealed_value"`
	}
	query := `SELECT m.revision, e.path,
		CASE WHEN e.sealed_value IS NULL THEN ` + valueColumn + ` END, e.sealed_value IS NOT NULL, ` + envelope + `
		FROM config_meta m LEFT JOIN config_entries e ON ` + filter + ` WHERE m.id = 'store'`
	if dialect == storeOracle {
		query = `SELECT m."revision", e."path",
			CASE WHEN e."sealed_value" IS NULL THEN e."value" END,
			CASE WHEN e."sealed_value" IS NULL THEN 0 ELSE 1 END, ` + oracleEnvelope + `
			FROM "config_meta" m LEFT JOIN "config_entries" e ON ` + filter + ` WHERE m."id" = 'store'`
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return StoreSnapshot{}, err
	}
	defer rows.Close()
	snapshot := StoreSnapshot{Entries: make(map[string]StoreEntry, len(paths))}
	for rows.Next() {
		var path sql.NullString
		var value []byte
		var entry StoreEntry
		var envelope sql.NullString
		if err := rows.Scan(&snapshot.Revision, &path, &value, &entry.Sealed, &envelope); err != nil {
			return StoreSnapshot{}, err
		}
		if path.Valid {
			entry.Value = value
			entry.Envelope = envelope.String
			snapshot.Entries[path.String] = entry
		}
	}
	if err := rows.Err(); err != nil {
		return StoreSnapshot{}, err
	}
	if snapshot.Revision == "" {
		return StoreSnapshot{}, fmt.Errorf("configuration store revision row is missing")
	}
	return snapshot, nil
}

// UpdateStore serializes writers before loading the snapshot. A nil change map
// skips the update, a non-nil map checks the revision, and a nil entry unsets a path.
func UpdateStore(ctx context.Context, db *sql.DB, paths []string, expectedRevision, actor string, prepare func(StoreSnapshot) (map[string]json.RawMessage, error)) (StoreSnapshot, error) {
	return UpdateStoreEntries(ctx, db, paths, expectedRevision, actor, func(snapshot StoreSnapshot) (map[string]StoreChange, error) {
		values, err := prepare(snapshot)
		if err != nil || values == nil {
			return nil, err
		}
		changes := make(map[string]StoreChange, len(values))
		for path, value := range values {
			changes[path] = StoreChange{Value: value}
		}
		return changes, nil
	})
}

// StoreChange replaces an entry with JSON or a sealed envelope. Its zero value removes the entry.
type StoreChange struct {
	Value       json.RawMessage
	SealedValue string
}

type storeAuditKey struct{}

type storeCheckKey struct{}

type StoreCheck func(func(context.Context, string, ...any) *sql.Row) error

func WithStoreCheck(ctx context.Context, check StoreCheck) context.Context {
	return context.WithValue(ctx, storeCheckKey{}, check)
}

// WithStoreAudit installs the application's post-commit configuration observer.
// It receives operation names and paths without setting values.
func WithStoreAudit(ctx context.Context, record func(action string, paths []string, actor string, metadata any)) context.Context {
	return context.WithValue(ctx, storeAuditKey{}, record)
}

// UpdateStoreEntries updates plain and sealed entries at the same global configuration revision.
func UpdateStoreEntries(ctx context.Context, db *sql.DB, paths []string, expectedRevision, actor string, prepare func(StoreSnapshot) (map[string]StoreChange, error)) (StoreSnapshot, error) {
	record, _ := ctx.Value(storeAuditKey{}).(func(string, []string, string, any))
	if record == nil {
		return updateStoreEntries(ctx, db, paths, expectedRevision, actor, prepare)
	}
	var ops map[string]string
	var before string
	stored, err := updateStoreEntries(ctx, db, paths, expectedRevision, actor, func(snapshot StoreSnapshot) (map[string]StoreChange, error) {
		changes, err := prepare(snapshot)
		if err != nil || len(changes) == 0 {
			return changes, err
		}
		before = snapshot.Revision
		ops = make(map[string]string, len(changes))
		for path, change := range changes {
			old, exists := snapshot.Entries[path]
			switch {
			case change.Value == nil && change.SealedValue == "":
				if exists {
					ops[path] = "unset"
				}
			case change.SealedValue != "" || old.Sealed || !bytes.Equal(old.Value, change.Value):
				ops[path] = "set"
			}
		}
		return changes, nil
	})
	if err == nil && len(ops) != 0 && stored.Revision != before {
		record("update", slices.Sorted(maps.Keys(ops)), actor, map[string]any{
			"ops": ops, "revision": map[string]string{"before": before, "after": stored.Revision},
		})
	}
	return stored, err
}

func updateStoreEntries(ctx context.Context, db *sql.DB, paths []string, expectedRevision, actor string, prepare func(StoreSnapshot) (map[string]StoreChange, error)) (StoreSnapshot, error) {
	dialect := storeDialectOf(db)
	if dialect != storeSQLite {
		options := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
		lock := `SELECT id FROM config_meta WHERE id = 'store' FOR UPDATE`
		if dialect == storeOracle {
			// The Oracle driver accepts default isolation, which is read committed.
			options = nil
			lock = `SELECT "id" FROM "config_meta" WHERE "id" = 'store' FOR UPDATE`
		}
		tx, err := db.BeginTx(ctx, options)
		if err != nil {
			return StoreSnapshot{}, storeError(err)
		}
		defer tx.Rollback()
		// Read entries in a separate statement so a writer that waited for the
		// lock sees the preceding writer's committed entries and revision.
		var id string
		if err := tx.QueryRowContext(ctx, lock).Scan(&id); err != nil {
			return StoreSnapshot{}, storeError(err)
		}
		return updateStore(ctx, tx, tx.Commit, dialect, paths, expectedRevision, actor, prepare)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	defer conn.Close()
	// Reserve the writer before reading. A deferred transaction could instead
	// fail on lock upgrade when another connection commits after the read.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	commit := func() error {
		_, err := conn.ExecContext(ctx, "COMMIT")
		committed = err == nil
		return err
	}
	return updateStore(ctx, conn, commit, dialect, paths, expectedRevision, actor, prepare)
}

type storeWriter interface {
	storeReader
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func updateStore(ctx context.Context, writer storeWriter, commit func() error, dialect storeDialect, paths []string, expectedRevision, actor string, prepare func(StoreSnapshot) (map[string]StoreChange, error)) (StoreSnapshot, error) {
	snapshot, err := loadStore(ctx, writer, paths, dialect)
	if err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	changes, err := prepare(snapshot)
	if err != nil || changes == nil {
		return snapshot, err
	}
	if snapshot.Revision != expectedRevision {
		return StoreSnapshot{}, revisionConflict(snapshot.Revision)
	}
	if len(changes) == 0 {
		return snapshot, nil
	}
	if check, ok := ctx.Value(storeCheckKey{}).(StoreCheck); ok {
		if err := check(writer.QueryRowContext); err != nil {
			return StoreSnapshot{}, err
		}
	}
	allowed := make(map[string]bool, len(paths))
	for _, path := range paths {
		allowed[path] = true
	}
	var delta int
	for path, change := range changes {
		if !allowed[path] || (change.Value != nil && (!json.Valid(change.Value) || change.SealedValue != "")) {
			return StoreSnapshot{}, fmt.Errorf("invalid configuration store change for %s", path)
		}
		_, exists := snapshot.Entries[path]
		removing := change.Value == nil && change.SealedValue == ""
		if removing && exists {
			delta--
		}
		if !removing && !exists {
			delta++
		}
	}
	countEntries := `SELECT count(*) FROM config_entries`
	deleteEntry := `DELETE FROM config_entries WHERE path = ?`
	const insertEntry = `INSERT INTO config_entries (path, value, sealed_value, updated_at, updated_by)
		VALUES (?, ?, NULLIF(?, ''), ?, NULLIF(?, ''))`
	const updateEntry = `UPDATE config_entries SET value = ?, sealed_value = NULLIF(?, ''),
		updated_at = ?, updated_by = NULLIF(?, '') WHERE path = ?`
	if dialect == storeOracle {
		countEntries = `SELECT count(*) FROM "config_entries"`
		deleteEntry = `DELETE FROM "config_entries" WHERE "path" = ?`
	}
	var count int
	if err := writer.QueryRowContext(ctx, countEntries).Scan(&count); err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	if count+delta > 2000 {
		return StoreSnapshot{}, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "config", Reason: "CONFIG_STORE_FULL", Message: "The configuration store is limited to 2000 entries."})
	}
	timestamp := time.Now().UTC().Truncate(time.Millisecond)
	var now any = timestamp
	if dialect == storeSQLite {
		// SQLite stores UTC ISO timestamps without the trailing Z.
		now = timestamp.Format("2006-01-02T15:04:05.000")
	}
	// Remove entries first so a batch can replace a path with another spelling
	// even when the table's collation treats both spellings as equal.
	for path, change := range changes {
		if _, exists := snapshot.Entries[path]; !exists || change.Value != nil || change.SealedValue != "" {
			continue
		}
		if _, err := writer.ExecContext(ctx, deleteEntry, path); err != nil {
			return StoreSnapshot{}, storeError(err)
		}
		delete(snapshot.Entries, path)
	}
	for path, change := range changes {
		if change.Value == nil && change.SealedValue == "" {
			continue
		}
		var value any
		if change.Value != nil {
			value = string(change.Value)
		}
		_, exists := snapshot.Entries[path]
		switch {
		case dialect == storeOracle:
			sealed := goora.Clob{String: change.SealedValue, Valid: change.SealedValue != ""}
			if exists {
				_, err = writer.ExecContext(ctx, `UPDATE "config_entries" SET "value" = ?, "sealed_value" = ?,
					"updated_at" = ?, "updated_by" = ? WHERE "path" = ?`, value, sealed, now, actor, path)
			} else {
				_, err = writer.ExecContext(ctx, `INSERT INTO "config_entries" ("path", "value", "sealed_value", "updated_at", "updated_by")
					VALUES (?, ?, ?, ?, ?)`, path, value, sealed, now, actor)
			}
		case dialect != storeMySQL:
			_, err = writer.ExecContext(ctx, insertEntry+` ON CONFLICT(path) DO UPDATE SET
				value = excluded.value, sealed_value = excluded.sealed_value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`, path, value, change.SealedValue, now, actor)
		case exists:
			_, err = writer.ExecContext(ctx, updateEntry, value, change.SealedValue, now, actor, path)
		default:
			_, err = writer.ExecContext(ctx, insertEntry, path, value, change.SealedValue, now, actor)
		}
		if err != nil {
			return StoreSnapshot{}, storeError(err)
		}
		snapshot.Entries[path] = StoreEntry{Value: change.Value, Sealed: change.SealedValue != ""}
	}
	advanceRevision := `UPDATE config_meta SET revision = revision + 1, updated_at = ? WHERE id = 'store'`
	readRevision := `SELECT revision FROM config_meta WHERE id = 'store'`
	if dialect == storeOracle {
		advanceRevision = `UPDATE "config_meta" SET "revision" = "revision" + 1, "updated_at" = ? WHERE "id" = 'store'`
		readRevision = `SELECT "revision" FROM "config_meta" WHERE "id" = 'store'`
	}
	if dialect == storeMySQL || dialect == storeOracle {
		if _, err := writer.ExecContext(ctx, advanceRevision, now); err != nil {
			return StoreSnapshot{}, storeError(err)
		}
		err = writer.QueryRowContext(ctx, readRevision).Scan(&snapshot.Revision)
	} else {
		err = writer.QueryRowContext(ctx, advanceRevision+` RETURNING revision`, now).Scan(&snapshot.Revision)
	}
	if err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	if err := commit(); err != nil {
		return StoreSnapshot{}, storeError(err)
	}
	return snapshot, nil
}

func revisionConflict(current string) error {
	return apierror.New(apierror.Options{
		Status: apierror.Aborted, Domain: "config", Reason: "CONFIG_REVISION_CONFLICT", Message: "The configuration store revision changed. Read it and retry.",
		Metadata: map[string]any{"current": current, "hint": "Read the configuration again and resubmit against its current store revision."},
	})
}

func storeError(err error) error {
	if err == nil {
		return nil
	}
	return apierror.New(apierror.Options{
		Status: apierror.Unavailable, Domain: "config", Reason: "CONFIG_STORE_UNAVAILABLE", Message: "The configuration store is unavailable.", Cause: err,
		Metadata: map[string]any{"hint": "Check the default database and apply pending migrations with db apply. To edit config.yml offline, use nocobase config set --target file."},
	})
}
