package department

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/database"
)

var (
	errScopeTooLarge    = errors.New("too many departments are visible to apply the department data scope (limit 20,000)")
	errScopeUnavailable = errors.New("department data scope is unavailable")
)

const visibleDepartments = `SELECT DISTINCT e."department_id" FROM "department_scope_entries" e
	JOIN "department_assignments" a ON a."department_id" = e."ancestor_id"
	WHERE a."user_id" = ? AND a."ended_at" IS NULL AND (? OR e."mode" = 'self') LIMIT 20001`

func visibleDepartmentIDs(ctx context.Context, db dbConnection, user string, descendants bool) ([]string, error) {
	var ids []string
	err := selectRows(ctx, db, visibleDepartments, []any{user, descendants}, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(ids) > 20000 {
		return nil, errScopeTooLarge
	}
	return ids, nil
}

func registerRecordScopes(db *sql.DB, authz *authorization.Service) error {
	for i, key := range []string{"department.myDepartment", "department.myDepartmentAndBelow"} {
		err := authz.RegisterRecordSelector(key, true, func(ctx context.Context, principal authorization.Principal, scope authorization.DataScope, _ json.RawMessage) (authorization.RecordLimit, error) {
			if principal.Type != authorization.UserPrincipal || principal.ID == "" {
				return authorization.RecordLimit{}, nil
			}
			return scopeRecords(ctx, db, principal.ID, scope.Collection, i == 1)
		}, "departmentId")
		if err != nil {
			return err
		}
	}
	return nil
}

func scopeRecords(ctx context.Context, db *sql.DB, user, name string, descendants bool) (authorization.RecordLimit, error) {
	return scopeFromDirectory(ctx, db, name, func(string) ([]string, error) {
		return visibleDepartmentIDs(ctx, dialectConnection(db, db), user, descendants)
	})
}

func scopeFromDirectory(ctx context.Context, db *sql.DB, name string, resolve func(string) ([]string, error)) (authorization.RecordLimit, error) {
	if strings.Contains(name, ".") {
		return authorization.RecordLimit{}, errScopeUnavailable
	}
	dialect, schema := "sqlite", "main."
	switch {
	case database.IsPostgres(db):
		dialect, schema = "postgres", ""
	case database.IsMySQL(db):
		dialect, schema = "mysql", ""
	case database.IsOracle(db):
		dialect, schema = "oracle", ""
	case database.IsOracle(db):
		dialect, schema = "oracle", ""
	}
	catalog, err := collection.LoadDialect(ctx, db, dialect, "")
	if err != nil {
		return authorization.RecordLimit{}, errScopeUnavailable
	}
	entry, exists := catalog.Lookup(name)
	if !exists || len(entry.PrimaryKey) != 1 {
		return authorization.RecordLimit{}, errScopeUnavailable
	}
	field, exists := entry.Fields["departmentId"]
	if _, relation := entry.Relations["departmentId"]; !exists || relation {
		return authorization.RecordLimit{}, errScopeUnavailable
	}
	primary := entry.Fields[entry.PrimaryKey[0]]
	conn := dialectConnection(db, db)
	departments, err := resolve(field.Type)
	if err != nil {
		return authorization.RecordLimit{}, err
	}
	if len(departments) > 20000 {
		return authorization.RecordLimit{}, errScopeTooLarge
	}
	if len(departments) == 0 {
		return authorization.RecordLimit{}, nil
	}
	quote := func(identifier string) string { return `"` + strings.ReplaceAll(identifier, `"`, `""`) + `"` }
	result := authorization.RecordLimit{}
	err = selectRows(ctx, conn, `SELECT `+quote(primary.Column)+` FROM `+schema+quote(entry.Table)+` WHERE `+quote(field.Column)+` IN (SELECT value FROM json_each(?))`, []any{encodeIDs(departments)}, func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		result.IDs = append(result.IDs, id)
		return nil
	})
	return result, err
}
