package stockseeds

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"nocobase.local/server/internal/migration"
)

func rootSet(username string) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		lookup := `SELECT id FROM ` + identifier(conn, "user") + ` WHERE username = ? LIMIT 1`
		switch {
		case isOracle(conn):
			lookup = `SELECT "id" FROM "user" WHERE "username" = ? FETCH FIRST 1 ROW ONLY`
		case isMSSQL(conn):
			lookup = `SELECT TOP (1) [id] FROM [user] WHERE [username] = ?`
		}
		var userID string
		err := conn.QueryRowContext(ctx, lookup, username).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := now(conn)
		if err := insertPermissionSet(ctx, conn, "root", now); err != nil {
			return err
		}
		return insertAssignment(ctx, conn, "user", userID, "root", now)
	}
}

func memberSet(ctx context.Context, conn migration.Conn) error {
	now := now(conn)
	if err := insertPermissionSet(ctx, conn, "member", now); err != nil {
		return err
	}
	return insertAssignment(ctx, conn, "authenticated", "*", "member", now)
}

func insertPermissionSet(ctx context.Context, conn migration.Conn, key, now string) error {
	title := `{"key":"permissionSets.builtIn.` + key + `","ns":"` + authorization + `"}`
	// The original query builder encodes the seed's already serialized grants as a JSON string.
	const grants = `"[]"`
	switch {
	case isOracle(conn):
		_, err := conn.ExecContext(ctx, `INSERT INTO "authorization_permission_sets" ("id", "key", "title", "grants", "created_at", "updated_at")
			SELECT ?, ?, ?, ?, `+oracleTimestamp+`, `+oracleTimestamp+` FROM dual
			WHERE NOT EXISTS (SELECT 1 FROM "authorization_permission_sets" WHERE "key" = ?)`, uuid.NewString(), key, title, grants, now, now, key)
		return err
	case isMSSQL(conn):
		_, err := conn.ExecContext(ctx, `INSERT INTO [authorization_permission_sets] ([id], [key], [title], [grants], [created_at], [updated_at])
			SELECT ?, ?, ?, ?, `+mssqlTimestamp+`, `+mssqlTimestamp+`
			WHERE NOT EXISTS (SELECT 1 FROM [authorization_permission_sets] WITH (UPDLOCK, HOLDLOCK) WHERE [key] = ?)`, uuid.NewString(), key, title, grants, now, now, key)
		return err
	}
	column := identifier(conn, "key")
	conflict := ` ON CONFLICT (` + column + `) DO NOTHING`
	if isMySQL(conn) {
		conflict = ` ON DUPLICATE KEY UPDATE id = id`
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO authorization_permission_sets (id, `+column+`, title, grants, created_at, updated_at)
		VALUES (?, ?, ?, '"[]"', ?, ?)`+conflict, uuid.NewString(), key, title, now, now)
	return err
}

func insertAssignment(ctx context.Context, conn migration.Conn, subjectType, subjectID, key, now string) error {
	id := subjectType + ":" + subjectID + ":" + key
	switch {
	case isOracle(conn):
		_, err := conn.ExecContext(ctx, `INSERT INTO "authorization_permission_set_assignments"
			("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
			SELECT ?, ?, ?, ?, `+oracleTimestamp+`, `+oracleTimestamp+` FROM dual
			WHERE NOT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" WHERE "id" = ?)`, id, subjectType, subjectID, key, now, now, id)
		return err
	case isMSSQL(conn):
		_, err := conn.ExecContext(ctx, `INSERT INTO [authorization_permission_set_assignments]
			([id], [subject_type], [subject_id], [permission_set_key], [created_at], [updated_at])
			SELECT ?, ?, ?, ?, `+mssqlTimestamp+`, `+mssqlTimestamp+`
			WHERE NOT EXISTS (SELECT 1 FROM [authorization_permission_set_assignments] WITH (UPDLOCK, HOLDLOCK) WHERE [id] = ?)`, id, subjectType, subjectID, key, now, now, id)
		return err
	}
	conflict := ` ON CONFLICT (id) DO NOTHING`
	if isMySQL(conn) {
		conflict = ` ON DUPLICATE KEY UPDATE id = id`
	}
	_, err := conn.ExecContext(ctx, `INSERT INTO authorization_permission_set_assignments
		(id, subject_type, subject_id, permission_set_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`+conflict, id, subjectType, subjectID, key, now, now)
	return err
}

func explicitMemberAssignments(ctx context.Context, conn migration.Conn) error {
	const legacy = `subject_type = 'authenticated' AND subject_id = '*' AND permission_set_key = 'member'`
	now := now(conn)
	assignmentID := `'user:' || u.id || ':member'`
	if isMySQL(conn) {
		assignmentID = `CONCAT('user:', u.id, ':member')`
	}
	insert := `INSERT INTO authorization_permission_set_assignments
		(id, subject_type, subject_id, permission_set_key, created_at, updated_at)
		SELECT ` + assignmentID + `, 'user', u.id, 'member', ?, ?
		FROM ` + identifier(conn, "user") + ` u
		CROSS JOIN (SELECT id FROM authorization_permission_set_assignments WHERE ` + legacy + ` LIMIT 1) legacy
		LEFT JOIN authorization_permission_set_assignments a
		  ON a.subject_type = 'user' AND a.subject_id = u.id AND a.permission_set_key = 'member'
		WHERE u.deleted_at IS NULL AND u.id > '' AND a.id IS NULL`
	remove := `DELETE FROM authorization_permission_set_assignments WHERE ` + legacy
	switch {
	case isOracle(conn):
		const legacy = `"subject_type" = 'authenticated' AND "subject_id" = '*' AND "permission_set_key" = 'member'`
		insert = `INSERT INTO "authorization_permission_set_assignments"
			("id", "subject_type", "subject_id", "permission_set_key", "created_at", "updated_at")
			SELECT 'user:' || u."id" || ':member', 'user', u."id", 'member', ` + oracleTimestamp + `, ` + oracleTimestamp + `
			FROM "user" u
			WHERE u."deleted_at" IS NULL AND u."id" IS NOT NULL
			  AND EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" WHERE ` + legacy + `)
			  AND NOT EXISTS (SELECT 1 FROM "authorization_permission_set_assignments" a
			                  WHERE a."subject_type" = 'user' AND a."subject_id" = u."id" AND a."permission_set_key" = 'member')`
		remove = `DELETE FROM "authorization_permission_set_assignments" WHERE ` + legacy
	case isMSSQL(conn):
		const legacy = `[subject_type] = N'authenticated' AND [subject_id] = N'*' AND [permission_set_key] = N'member'`
		insert = `INSERT INTO [authorization_permission_set_assignments]
			([id], [subject_type], [subject_id], [permission_set_key], [created_at], [updated_at])
			SELECT CONCAT(N'user:', u.[id], N':member'), N'user', u.[id], N'member', ` + mssqlTimestamp + `, ` + mssqlTimestamp + `
			FROM [user] u
			WHERE u.[deleted_at] IS NULL AND u.[id] > N''
			  AND EXISTS (SELECT 1 FROM [authorization_permission_set_assignments] WHERE ` + legacy + `)
			  AND NOT EXISTS (SELECT 1 FROM [authorization_permission_set_assignments] a WITH (UPDLOCK, HOLDLOCK)
			                  WHERE a.[subject_type] = N'user' AND a.[subject_id] = u.[id] AND a.[permission_set_key] = N'member')`
		remove = `DELETE FROM [authorization_permission_set_assignments] WHERE ` + legacy
	}
	if _, err := conn.ExecContext(ctx, insert, now, now); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, remove)
	return err
}
