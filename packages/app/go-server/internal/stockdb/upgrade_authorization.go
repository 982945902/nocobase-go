package stockdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
)

// This is the frozen defineAuthorizationMigrationV1 format. The journal rows
// also remain readable to the original TypeScript rollback implementation.
type authorizationUpgrade struct {
	name, journal string
	mappings      map[grantOperation][]grantOperation
	humanOnly     map[grantOperation]bool
	agentIDs      map[grantOperation]string
	exactKeys     bool
	prepareGrants func([]wireGrant, bool) ([]wireGrant, error)
	prepareRule   func(grantResource, []wireAction) (grantResource, []wireAction, error)
}

type authorizationTable struct {
	logical, physical, primary string
	fields                     []authorizationField
}

type authorizationField struct{ logical, physical string }

var authorizationTables = []authorizationTable{
	{"authorizationPermissionSets", "authorization_permission_sets", "id", []authorizationField{{"key", "key"}, {"grants", "grants"}}},
	{"apikey", "apikey", "id", []authorizationField{{"permissions", "permissions"}, {"metadata", "metadata"}}},
	{"apiKeySystemKeys", "api_key_system_keys", "identity_id", []authorizationField{{"importRequest", "import_request"}}},
	{"authorizationDefaultAccessRules", "authorization_default_access_rules", "id", ruleUpgradeFields},
	{"authorizationSharingRules", "authorization_sharing_rules", "id", ruleUpgradeFields},
	{"authorizationRestrictionRules", "authorization_restriction_rules", "id", ruleUpgradeFields},
	{"agAgents", "ag_agents", "id", []authorizationField{{"actions", "actions"}, {"revision", "revision"}}},
}

var ruleUpgradeFields = []authorizationField{{"resourceType", "resource_type"}, {"resourceId", "resource_id"}, {"actions", "actions"}}

type authorizationPatch struct {
	Table  string         `json:"table"`
	ID     string         `json:"id"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

type grantDatabase interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type grantStore struct {
	grantDatabase
	prefix string
}

func (upgrade authorizationUpgrade) run(ctx context.Context, conn grantStore, now time.Time) error {
	stamp := sqliteTimestamp(now)
	journalStamp := now.Local().Format("2006-01-02T15:04:05.000")
	prefix := "authz-" + digestHex(upgrade.name)[:32] + "-"
	agentTargets := upgrade.agentActionTargets()
	for _, table := range authorizationTables {
		fields := []string{table.primary}
		for _, field := range table.fields {
			fields = append(fields, field.physical)
		}
		statement := `SELECT ` + strings.Join(fields, ", ") + ` FROM ` + conn.prefix + table.physical
		var cursor []any
		for {
			query := statement
			if len(cursor) > 0 {
				query += ` WHERE ` + table.primary + ` > $1`
			}
			query += ` ORDER BY ` + table.primary + ` LIMIT 100`
			batch, err := readAuthorizationRows(ctx, conn, table, query, cursor)
			if err != nil {
				return fmt.Errorf("read authorization %s: %w", table.logical, err)
			}
			for _, row := range batch {
				change, err := upgrade.patch(ctx, conn, table, row, agentTargets)
				if err != nil {
					return fmt.Errorf("migrate authorization %s/%s: %w", table.logical, row.id, err)
				}
				if len(change.After) == 0 {
					continue
				}
				if err := writeAuthorizationChange(ctx, conn, upgrade.journal, prefix, journalStamp, stamp, table, change); err != nil {
					return fmt.Errorf("write authorization %s/%s: %w", table.logical, row.id, err)
				}
			}
			if len(batch) < 100 {
				break
			}
			cursor = []any{batch[len(batch)-1].id}
		}
	}
	return nil
}

type authorizationRow struct {
	id     string
	values map[string]sql.NullString
}

func (row authorizationRow) text(field string) string { return row.values[field].String }

func readAuthorizationRows(ctx context.Context, conn grantStore, table authorizationTable, query string, args []any) ([]authorizationRow, error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []authorizationRow
	values := make([]sql.NullString, len(table.fields))
	destinations := make([]any, len(values)+1)
	for i := range values {
		destinations[i+1] = &values[i]
	}
	for rows.Next() {
		row := authorizationRow{values: make(map[string]sql.NullString, len(values))}
		destinations[0] = &row.id
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		for i, field := range table.fields {
			row.values[field.logical] = values[i]
		}
		batch = append(batch, row)
	}
	return batch, rows.Err()
}

func (upgrade authorizationUpgrade) patch(ctx context.Context, conn grantStore, table authorizationTable, row authorizationRow, agentTargets map[string][]string) (authorizationPatch, error) {
	change := authorizationPatch{table.logical, row.id, map[string]any{}, map[string]any{}}
	switch table.logical {
	case "authorizationPermissionSets":
		key := row.text("key")
		systemKey := strings.HasPrefix(key, "system-key-")
		if systemKey && upgrade.exactKeys {
			err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+conn.prefix+`api_key_system_keys WHERE identity_id = $1)`, strings.TrimPrefix(key, "system-key-")).Scan(&systemKey)
			if err != nil {
				return change, err
			}
		}
		before := unwrapGrantJSON(row.text("grants"))
		grants, err := decodeGrantJSON[[]wireGrant]([]byte(before))
		if err != nil {
			return change, err
		}
		next, _, err := upgrade.grants(grants, nil, systemKey, false)
		if err != nil {
			return change, err
		}
		change.setJSON("grants", before, next)
	case "apikey":
		for _, column := range []string{"permissions", "metadata"} {
			if !row.values[column].Valid {
				continue
			}
			value, err := upgrade.credentialJSON(row.text(column), column == "metadata")
			if err != nil {
				return change, err
			}
			change.set(column, row.text(column), value)
		}
	case "apiKeySystemKeys":
		value := row.values["importRequest"]
		if value.Valid && value.String != "held" {
			next, err := upgrade.digest(value.String)
			if err != nil {
				return change, err
			}
			change.set("importRequest", value.String, next)
		}
	case "agAgents":
		before := unwrapGrantJSON(row.text("actions"))
		actions, err := decodeGrantJSON[[]string]([]byte(before))
		if err != nil {
			return change, err
		}
		change.setJSON("actions", before, migrateAgentActions(actions, agentTargets))
	default:
		before := unwrapGrantJSON(row.text("actions"))
		actions, err := decodeGrantJSON[[]wireAction]([]byte(before))
		if err != nil {
			return change, err
		}
		resource, next, err := upgrade.rule(grantResource{row.text("resourceType"), row.text("resourceId")}, actions)
		if err != nil {
			return change, err
		}
		change.set("resourceType", row.text("resourceType"), resource.Type)
		change.set("resourceId", row.text("resourceId"), resource.ID)
		change.setJSON("actions", before, next)
	}
	return change, nil
}

func (change authorizationPatch) set(field string, before, after any) {
	if !reflect.DeepEqual(before, after) {
		change.Before[field] = before
		change.After[field] = after
	}
}

func (change authorizationPatch) setJSON(field, before string, after any) {
	encoded, err := json.Marshal(after)
	if err != nil {
		// Values are typed grants or already decoded JSON.
		panic(err)
	}
	if !grantJSONEqual([]byte(before), encoded) {
		change.Before[field] = json.RawMessage(before)
		change.After[field] = json.RawMessage(encoded)
	}
}

func writeAuthorizationChange(ctx context.Context, conn grantStore, journal, prefix, journalStamp, rowStamp string, table authorizationTable, change authorizationPatch) error {
	value, err := json.Marshal(change)
	if err != nil {
		return err
	}
	encodedID, err := encodeGrantJSON([]string{change.Table, change.ID})
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO `+conn.prefix+journal+` (key, value, updated_at) VALUES ($1, $2, $3)`,
		prefix+digestHex(encodedID), string(grantRaw(string(value))), journalStamp); err != nil {
		return err
	}
	return updateAuthorizationRow(ctx, conn, table, change.ID, change.After, rowStamp)
}

func updateAuthorizationRow(ctx context.Context, conn grantStore, table authorizationTable, id string, patch map[string]any, rowStamp string) error {
	var assignments []string
	var args []any
	for _, field := range table.fields {
		if value, ok := patch[field.logical]; ok {
			assignments = append(assignments, fmt.Sprintf("%s = $%d", field.physical, len(args)+1))
			if raw, ok := value.(json.RawMessage); ok {
				value = string(grantRaw(string(raw)))
			}
			args = append(args, value)
		}
	}
	switch table.logical {
	case "authorizationPermissionSets":
		assignments = append(assignments, fmt.Sprintf("revision = $%d", len(args)+1))
		args = append(args, uuid.NewString())
	case "agAgents":
		assignments = append(assignments, `revision = revision + 1`)
	}
	assignments = append(assignments, fmt.Sprintf("updated_at = $%d", len(args)+1))
	args = append(args, rowStamp, id)
	_, err := conn.ExecContext(ctx, `UPDATE `+conn.prefix+table.physical+` SET `+strings.Join(assignments, ", ")+` WHERE `+table.primary+fmt.Sprintf(" = $%d", len(args)), args...)
	return err
}

func digestHex(text string) string {
	value := sha256.Sum256([]byte(text))
	return hex.EncodeToString(value[:])
}

func sqliteTimestamp(now time.Time) string {
	return now.UTC().Format("2006-01-02T15:04:05.000Z")
}
