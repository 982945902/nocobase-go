package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"nocobase.local/server/internal/migration"
)

type storageKind uint8

const (
	storageText storageKind = iota
	storageInteger
	storageBoolean
	storageDate
	storageTimestamp
)

type storageField struct {
	name, column string
	kind         storageKind
	nullable     bool
}

type storageTable struct {
	name        string
	fields      []storageField
	assignments bool
}

var storageTables = map[string]storageTable{
	"organizationDepartments": {`"organization_departments"`, []storageField{
		{"id", `"id"`, storageText, false},
		{"name", `"name"`, storageText, false},
		{"parentId", `"parent_id"`, storageText, true},
		{"sort", `"sort"`, storageInteger, false},
		{"status", `"status"`, storageText, false},
	}, false},
	"organizationPositions": {`"organization_positions"`, []storageField{
		{"id", `"id"`, storageText, false},
		{"departmentId", `"department_id"`, storageText, false},
		{"name", `"name"`, storageText, false},
		{"isHead", `"is_head"`, storageBoolean, false},
		{"isDefault", `"is_default"`, storageBoolean, false},
		{"sort", `"sort"`, storageInteger, false},
		{"status", `"status"`, storageText, false},
	}, false},
	"organizationAssignments": {`"organization_assignments"`, []storageField{
		{"id", `"id"`, storageText, false},
		{"userId", `"user_id"`, storageText, false},
		{"positionId", `"position_id"`, storageText, false},
		{"isPrimary", `"is_primary"`, storageBoolean, false},
		{"startDate", `"start_date"`, storageDate, false},
		{"endDate", `"end_date"`, storageDate, true},
		{"status", `"status"`, storageText, false},
	}, true},
}

var (
	storageCreatedAt = storageField{"createdAt", `"created_at"`, storageTimestamp, false}
	storageUpdatedAt = storageField{"updatedAt", `"updated_at"`, storageTimestamp, false}
)

// Lock acquires the organization write lock in the caller's PostgreSQL transaction.
func Lock(ctx context.Context, tx *sql.Tx) error {
	return lockOrganization(ctx, tx, postgresDialect)
}

// Storage exposes the PostgreSQL persistence operations used by the organization plugin.
// The caller owns the write transaction and must acquire Lock before issuing a write.
func Storage(ctx context.Context, conn migration.Conn, method string, input json.RawMessage) (any, error) {
	var tx *sql.Tx
	switch method {
	case "load", "revision":
	case "create", "update", "delete", "bump", "primary":
		var ok bool
		tx, ok = conn.(*sql.Tx)
		if !ok || tx == nil {
			return nil, fmt.Errorf("organization storage %s requires a transaction", method)
		}
	default:
		return nil, fmt.Errorf("unknown organization storage method %q", method)
	}

	switch method {
	case "revision":
		var revision string
		if err := conn.QueryRowContext(ctx, `SELECT "revision" FROM "organization_revision" WHERE "id"=1`).Scan(&revision); err != nil {
			return nil, err
		}
		return revision, nil
	case "bump":
		var args struct{ Revision string }
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		result, err := tx.ExecContext(ctx, `UPDATE "organization_revision" SET "revision"=? WHERE "id"=1`, args.Revision)
		if err != nil {
			return nil, err
		}
		return nil, expectOne(result, "organization revision")
	case "primary":
		var args struct {
			IDs          []string
			DepartmentID *string
		}
		if err := json.Unmarshal(input, &args); err != nil {
			return nil, err
		}
		if len(args.IDs) == 0 {
			return nil, nil
		}
		return nil, projectPrimary(ctx, tx, postgresDialect, map[string][]string{parentKey(args.DepartmentID): args.IDs})
	}

	var args struct {
		Table      string
		ActiveOnly bool
		ID         string
		Rows       []map[string]json.RawMessage
		Values     map[string]json.RawMessage
	}
	if err := json.Unmarshal(input, &args); err != nil {
		return nil, err
	}
	table, ok := storageTables[args.Table]
	if !ok {
		return nil, fmt.Errorf("unknown organization storage table %q", args.Table)
	}
	switch method {
	case "load":
		return table.load(ctx, conn, args.ActiveOnly)
	case "create":
		return nil, table.create(ctx, tx, args.Rows)
	case "update":
		return nil, table.update(ctx, tx, args.ID, args.Values)
	default: // delete
		_, err := tx.ExecContext(ctx, `DELETE FROM `+table.name+` WHERE "id"=?`, args.ID)
		return nil, err
	}
}

func storageColumns(fields []storageField) string {
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = field.column
	}
	return strings.Join(columns, ",")
}

func (table storageTable) load(ctx context.Context, conn migration.Conn, activeOnly bool) (any, error) {
	if activeOnly && !table.assignments {
		return nil, fmt.Errorf("organization storage activeOnly applies to assignments")
	}
	fields := table.fields
	if table.assignments {
		fields = append(fields, storageCreatedAt)
	}
	query := `SELECT ` + storageColumns(fields) + ` FROM ` + table.name
	if activeOnly {
		query += ` WHERE "status"='active'`
	}
	values := make([]any, len(fields))
	targets := make([]any, len(fields))
	for i := range values {
		targets[i] = &values[i]
	}
	out := make([]map[string]any, 0)
	err := walkRows(ctx, conn, query, func(rows *sql.Rows) error {
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		row := make(map[string]any, len(fields))
		for i, field := range fields {
			value := values[i]
			if instant, ok := value.(time.Time); ok {
				if field.kind == storageDate {
					value = instant.Format(time.DateOnly)
				} else {
					value = instant.UTC().Format(timestampFormat)
				}
			}
			row[field.name] = value
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (table storageTable) create(ctx context.Context, tx *sql.Tx, rows []map[string]json.RawMessage) error {
	if len(rows) == 0 {
		return nil
	}
	fields := append(table.fields, storageCreatedAt, storageUpdatedAt)
	args := make([]any, 0, len(rows)*len(fields))
	for i, row := range rows {
		if len(row) != len(fields) {
			return fmt.Errorf("unexpected fields in organization storage row %d", i)
		}
		for _, field := range fields {
			arg, err := field.bind(row[field.name])
			if err != nil {
				return fmt.Errorf("organization storage row %d: %w", i, err)
			}
			args = append(args, arg)
		}
	}
	group := `(` + strings.Repeat(`?,`, len(fields)-1) + `?)`
	query := `INSERT INTO ` + table.name + ` (` + storageColumns(fields) + `) VALUES ` + strings.Repeat(group+`,`, len(rows)-1) + group
	_, err := tx.ExecContext(ctx, query, args...)
	return err
}

func (table storageTable) update(ctx context.Context, tx *sql.Tx, id string, values map[string]json.RawMessage) error {
	fields := append(table.fields[1:], storageUpdatedAt)
	sets := make([]string, 0, len(values))
	args := make([]any, 0, len(values)+1)
	for _, field := range fields {
		if raw, ok := values[field.name]; ok {
			arg, err := field.bind(raw)
			if err != nil {
				return err
			}
			sets = append(sets, field.column+`=?`)
			args = append(args, arg)
		}
	}
	if len(sets) == 0 || len(sets) != len(values) {
		return fmt.Errorf("unexpected fields in organization storage update")
	}
	args = append(args, id)
	_, err := tx.ExecContext(ctx, `UPDATE `+table.name+` SET `+strings.Join(sets, ",")+` WHERE "id"=?`, args...)
	return err
}

func (field storageField) bind(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		if field.nullable && len(raw) != 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("organization storage requires %s", field.name)
	}
	value, err := field.decode(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid organization storage field %s: %w", field.name, err)
	}
	return value, nil
}

func (field storageField) decode(raw json.RawMessage) (any, error) {
	switch field.kind {
	case storageInteger:
		var value int64
		err := json.Unmarshal(raw, &value)
		return value, err
	case storageBoolean:
		var value bool
		err := json.Unmarshal(raw, &value)
		return value, err
	default:
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		switch field.kind {
		case storageDate:
			return time.Parse(time.DateOnly, value)
		case storageTimestamp:
			return time.Parse(time.RFC3339Nano, value)
		default:
			return value, nil
		}
	}
}
