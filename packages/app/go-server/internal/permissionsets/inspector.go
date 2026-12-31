package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

// StoredSet reads a Permission Set with its administration flags, including hidden sets.
func StoredSet(ctx context.Context, db *sql.DB, authz *authorization.Service, key string) (permissionSet, error) {
	set, err := findSet(ctx, db, key)
	if err != nil {
		return set, err
	}
	flags, err := (&handler{db: db, authz: authz}).protection(ctx, db, key)
	set.summarize(flags)
	return set, err
}

// StoredSets includes hidden sets because their grants also affect authorization.
func StoredSets(ctx context.Context, db *sql.DB) ([]permissionSet, error) {
	rows, err := db.QueryContext(ctx, `SELECT "key", "revision", "title", "grants" FROM "authorization_permission_sets" ORDER BY "key"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sets := []permissionSet{}
	for rows.Next() {
		set, err := readSet(rows)
		if err != nil {
			return nil, err
		}
		sets = append(sets, set)
	}
	return sets, rows.Err()
}

// SetSources returns the assignments that bring each set to the inspected subject.
func SetSources(ctx context.Context, db *sql.DB, holders []authorization.Subject) (map[string][]authorization.Subject, error) {
	input, err := json.Marshal(holders)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `WITH holders AS (`+subjectRows(db)+`)
		SELECT a."permission_set_key", a."subject_type", a."subject_id" FROM "authorization_permission_set_assignments" a
		WHERE EXISTS (SELECT 1 FROM holders h WHERE `+subjectMatch(db)+`) ORDER BY a."id"`, string(input))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sources := map[string][]authorization.Subject{}
	for rows.Next() {
		var key string
		var subject authorization.Subject
		if err := rows.Scan(&key, &subject.Type, &subject.ID); err != nil {
			return nil, err
		}
		sources[key] = append(sources[key], subject)
	}
	return sources, rows.Err()
}

func subjectRows(db *sql.DB) string {
	if database.IsOracle(db) {
		return `SELECT type, id FROM JSON_TABLE(?, '$[*]' COLUMNS (type VARCHAR2(255) PATH '$.type', id VARCHAR2(255) PATH '$.id'))`
	}
	if database.IsMySQL(db) {
		return `SELECT type, id FROM JSON_TABLE(?, '$[*]' COLUMNS (type VARCHAR(255) PATH '$.type', id VARCHAR(255) PATH '$.id')) AS entries`
	}
	if database.IsPostgres(db) {
		return `SELECT type, id FROM jsonb_to_recordset(CAST(? AS jsonb)) AS x(type text, id text)`
	}
	return `SELECT json_extract(value, '$.type') AS type, json_extract(value, '$.id') AS id FROM json_each(?)`
}

func subjectMatch(db *sql.DB) string {
	if database.IsMySQL(db) {
		return `CAST(h.type AS BINARY) = CAST(a."subject_type" AS BINARY) AND CAST(h.id AS BINARY) = CAST(a."subject_id" AS BINARY)`
	}
	return `h.type = a."subject_type" AND h.id = a."subject_id"`
}
