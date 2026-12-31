package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

type grantTable struct {
	table, primary string
	columns        []string
}

var approvalGrantTables = map[string]grantTable{
	"authorizationPermissionSets": {"authorization_permission_sets", "id", []string{"grants"}},
	"apikey":                      {"apikey", "id", []string{"permissions", "metadata"}},
	"apiKeySystemKeys":            {"api_key_system_keys", "identity_id", []string{"importRequest"}},
	"agAgents":                    {"ag_agents", "id", []string{"actions"}},
}

func hasApprovalMigrationTable(ctx context.Context, conn migration.Conn, table string) (bool, error) {
	postgres, err := migrationPostgres(ctx, conn)
	if err != nil {
		return false, err
	}
	statement := `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?`
	if postgres {
		statement = `SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name=?`
	} else if approvalMySQL(conn) {
		statement = `SELECT count(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?`
	}
	var count int
	if approvalOracle(conn) {
		err = approvalDDLConn(conn).QueryRowContext(ctx, `SELECT count(*) FROM user_tables WHERE table_name=?`, table).Scan(&count)
	} else {
		err = conn.QueryRowContext(ctx, statement, table).Scan(&count)
	}
	return count > 0, err
}

func journalKey(entry grantJournal) string {
	return "authz-" + sha(grantsMigration)[:32] + "-" + sha(jsonText([]string{entry.Table, entry.ID}))
}

func writeGrantJournal(ctx context.Context, conn migration.Conn, entry grantJournal) error {
	if _, err := conn.ExecContext(ctx, `INSERT INTO approval_flow_authorization_journal (key,value,updated_at) VALUES (?,?,?)`, journalKey(entry), jsonText(entry), now()); err != nil {
		return err
	}
	return patchGrantFields(ctx, conn, entry.Table, entry.ID, entry.After)
}

func patchGrantFields(ctx context.Context, conn migration.Conn, kind, id string, values map[string]json.RawMessage) error {
	table := approvalGrantTables[kind]
	if table.table == "" {
		return fmt.Errorf("unsupported authorization journal table %q", kind)
	}
	parts := []string{}
	args := []any{}
	for _, column := range table.columns {
		raw, changed := values[column]
		if !changed {
			continue
		}
		var value any = string(raw)
		if column != "grants" && column != "actions" {
			var text sql.NullString
			if string(raw) != "null" {
				if err := json.Unmarshal(raw, &text.String); err != nil {
					return err
				}
				text.Valid = true
			}
			value = text
		}
		parts = append(parts, approvalTable(column)+"=?")
		args = append(args, value)
	}
	if len(parts) != len(values) || len(parts) == 0 {
		return fmt.Errorf("unexpected authorization journal columns for %s", kind)
	}
	if kind == "authorizationPermissionSets" {
		parts = append(parts, "revision=?")
		args = append(args, uuid.NewString())
	}
	if kind == "agAgents" {
		parts = append(parts, "revision=revision+1")
	}
	parts = append(parts, "updated_at=?")
	args = append(args, now(), id)
	_, err := conn.ExecContext(ctx, "UPDATE "+table.table+" SET "+strings.Join(parts, ",")+" WHERE "+table.primary+"=?", args...)
	return err
}

func migrateApprovalCredentials(ctx context.Context, conn migration.Conn) error {
	for _, kind := range []string{"apikey", "apiKeySystemKeys", "agAgents"} {
		table := approvalGrantTables[kind]
		present, err := hasApprovalMigrationTable(ctx, conn, table.table)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		cols := []string{table.primary}
		for _, name := range table.columns {
			cols = append(cols, "CAST("+approvalTable(name)+" AS text)")
		}
		rows, err := conn.QueryContext(ctx, "SELECT "+strings.Join(cols, ",")+" FROM "+table.table+" ORDER BY "+table.primary)
		if err != nil {
			return err
		}
		type row struct {
			id     string
			fields []sql.NullString
		}
		var candidates []row
		for rows.Next() {
			item := row{fields: make([]sql.NullString, len(table.columns))}
			dest := []any{&item.id}
			for index := range item.fields {
				dest = append(dest, &item.fields[index])
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return err
			}
			candidates = append(candidates, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, item := range candidates {
			entry := grantJournal{Table: kind, ID: item.id, Before: make(map[string]json.RawMessage), After: make(map[string]json.RawMessage)}
			for index, field := range item.fields {
				if !field.Valid || field.String == "" {
					continue
				}
				column := table.columns[index]
				before, after, err := credentialChange(column, field.String)
				if err != nil {
					return err
				}
				if after == nil {
					continue
				}
				entry.Before[column], entry.After[column] = before, after
			}
			if len(entry.After) > 0 {
				if err := writeGrantJournal(ctx, conn, entry); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func credentialChange(column, raw string) (json.RawMessage, json.RawMessage, error) {
	if column == "actions" {
		var items []string
		if err := decodeStoredJSON(raw, &items); err != nil {
			return nil, nil, err
		}
		result := []string{}
		for _, action := range items {
			if !slices.Contains(result, action) {
				result = append(result, action)
			}
		}
		if len(result) == len(items) {
			return nil, nil, nil
		}
		return json.RawMessage(raw), json.RawMessage(jsonText(result)), nil
	}
	if column == "importRequest" && raw == "held" {
		return nil, nil, nil
	}
	if column != "importRequest" && !strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return nil, nil, nil
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, nil, err
	}
	if data == nil {
		return nil, nil, nil
	}
	var changed bool
	var err error
	switch column {
	case "permissions":
		if string(data["$v"]) != `"2"` {
			return nil, nil, nil
		}
		changed, err = changePermissionObject(data)
	case "metadata":
		if data["permissions"] == nil {
			return nil, nil, nil
		}
		var metadata map[string]json.RawMessage
		if err := json.Unmarshal(data["permissions"], &metadata); err != nil {
			return nil, nil, err
		}
		changed, err = changePermissionObject(metadata)
		if changed {
			data["permissions"] = json.RawMessage(jsonText(metadata))
		}
	case "importRequest":
		changed, err = changePermissionDigest(data)
	}
	if err != nil || !changed {
		return nil, nil, err
	}
	return json.RawMessage(jsonText(raw)), json.RawMessage(jsonText(jsonText(data))), nil
}

func changePermissionObject(data map[string]json.RawMessage) (bool, error) {
	if len(data["grants"]) == 0 {
		return false, nil
	}
	var grants []authorization.Grant
	if err := json.Unmarshal(data["grants"], &grants); err != nil {
		return false, err
	}
	result := approvalGrants(grants, true)
	if reflect.DeepEqual(grants, result) {
		return false, nil
	}
	data["grants"] = json.RawMessage(jsonText(result))
	return true, nil
}

func changePermissionDigest(data map[string]json.RawMessage) (bool, error) {
	var encoded []string
	if err := json.Unmarshal(data["grants"], &encoded); err != nil {
		return false, err
	}
	var grants []authorization.Grant
	for _, entry := range encoded {
		var fields []json.RawMessage
		if err := json.Unmarshal([]byte(entry), &fields); err != nil {
			return false, err
		}
		if len(fields) != 4 {
			return false, fmt.Errorf("invalid approval system key grant")
		}
		var resource authorization.Resource
		var action authorization.GrantAction
		for index, target := range []any{&resource.Type, &resource.ID, &action.Action} {
			if err := json.Unmarshal(fields[index], target); err != nil {
				return false, err
			}
		}
		action.Policy = fields[3]
		grants = append(grants, authorization.Grant{Resource: resource, Actions: []authorization.GrantAction{action}})
	}
	result := approvalGrants(grants, true)
	if reflect.DeepEqual(grants, result) {
		return false, nil
	}
	after := []string{}
	for _, grant := range result {
		for _, action := range grant.Actions {
			after = append(after, jsonText([]any{grant.Resource.Type, grant.Resource.ID, action.Action, action.Policy}))
		}
	}
	slices.Sort(after)
	data["grants"] = json.RawMessage(jsonText(slices.Compact(after)))
	return true, nil
}

func validateGrantJournal(ctx context.Context, conn migration.Conn, key string, entry grantJournal) error {
	table := approvalGrantTables[entry.Table]
	if table.table == "" || key != journalKey(entry) || len(entry.Before) != len(entry.After) || len(entry.Before) == 0 {
		return fmt.Errorf("invalid approval authorization journal")
	}
	for column, afterRaw := range entry.After {
		if !slices.Contains(table.columns, column) || len(entry.Before[column]) == 0 {
			return fmt.Errorf("invalid approval authorization journal column %q", column)
		}
		var current sql.NullString
		if err := conn.QueryRowContext(ctx, "SELECT CAST("+approvalTable(column)+" AS text) FROM "+table.table+" WHERE "+table.primary+"=?", entry.ID).Scan(&current); err != nil {
			return err
		}
		var value, after any
		if column == "grants" || column == "actions" {
			if err := decodeStoredJSON(current.String, &value); err != nil {
				return err
			}
		} else if current.Valid {
			value = current.String
		}
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			return err
		}
		if !reflect.DeepEqual(value, after) {
			return fmt.Errorf("authorization data changed after migration: %s/%s", entry.Table, entry.ID)
		}
	}
	return nil
}
