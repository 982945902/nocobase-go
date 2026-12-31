package approvals

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/migration"
)

const PackageName = "@nocobase/app-plugin-approvals"

// schema.json records the DDL and collection documents emitted by the original
// collection builder for its approvals migrations on the supported dialects.
//
//go:embed schema.json
var schemaData []byte

type collectionMetadata struct {
	Name, Document string
	Revision       int
}

type schemaStep struct {
	SQLite, Postgres, MySQL, MariaDB, Oracle, Tables []string
	Metadata                                         []collectionMetadata
}

func Migrations() []migration.Migration {
	var steps map[string]schemaStep
	if err := json.Unmarshal(schemaData, &steps); err != nil {
		panic(err)
	}
	create := steps["202612170001"]
	journal := steps["202612230001"]
	return []migration.Migration{
		approvalMigration("202612170001_approvals_create_collections", "a3bd8df6f124037c5db330580868a2569945e41c7b3519f7bb918d700eafc854", create.up, create.down),
		approvalMigration("202612200001_approval_version_hooks", "7119058b42a6674700a745775e13095fe522274a49b6ea7f5db98c785905d1ab", alterApprovalCollection("approval_flow_versions", "compiled_hooks", "text", steps["202612200001"], true, nil), alterApprovalCollection("approval_flow_versions", "compiled_hooks", "text", create, false, nil)),
		approvalMigration("202612230001_approval_settings_page_access", "71b527e64c8b490655ac049e46d42c3e6c0cea343f9dcaa9f7551060cd637483", func(ctx context.Context, conn migration.Conn) error {
			if err := journal.up(ctx, conn); err != nil {
				return err
			}
			return migrateApprovalGrants(ctx, conn)
		}, func(ctx context.Context, conn migration.Conn) error {
			if err := restoreApprovalGrants(ctx, conn); err != nil {
				return err
			}
			return journal.down(ctx, conn)
		}),
		approvalMigration("202612230002_approval_run_revision_cause", "e51c3297022c980c76cde823bba51c4d002e4029198d3d0e3f865355ca17fa3a", alterApprovalCollection("approval_flow_runs", "revision_cause", "varchar(16)", steps["202612230002"], true, nil), alterApprovalCollection("approval_flow_runs", "revision_cause", "varchar(16)", create, false, nil)),
		approvalMigration("202612240001_approval_document_plugin_source", "c77180f7af05de143b353c821eaf7264e71be2da5e092855422d343c2f259c65", alterApprovalCollection("approval_flow_documents", "plugin_source", "varchar(255)", steps["202612240001"], true, backfillPluginSource), alterApprovalCollection("approval_flow_documents", "plugin_source", "varchar(255)", create, false, nil)),
	}
}

func approvalMigration(name, hash string, up, down migration.Action) migration.Migration {
	wrap := func(action migration.Action) migration.Action {
		return func(ctx context.Context, conn migration.Conn) error {
			return action(ctx, approvalRuntimeConn(conn, approvalMySQL(conn)))
		}
	}
	return migration.Migration{Source: migration.Source{PackageName: PackageName, Name: name, Checksum: hash}, Up: wrap(up), Down: wrap(down)}
}

func migrationPostgres(ctx context.Context, conn migration.Conn) (bool, error) {
	if approvalOracle(conn) {
		return false, nil
	}
	var truth string
	err := conn.QueryRowContext(ctx, "SELECT CAST(TRUE AS text)").Scan(&truth)
	return truth == "true", err
}

func (step schemaStep) up(ctx context.Context, conn migration.Conn) error {
	postgres, err := migrationPostgres(ctx, conn)
	if err != nil {
		return err
	}
	ddl := step.SQLite
	var now any = time.Now().UTC().UnixMilli()
	if postgres {
		ddl = step.Postgres
		now = time.Now().UTC()
	} else if approvalOracle(conn) {
		ddl = step.Oracle
		now = time.Now().UTC()
	} else if approvalMySQL(conn) {
		var version string
		if err := conn.QueryRowContext(ctx, `SELECT VERSION()`).Scan(&version); err != nil {
			return err
		}
		ddl = step.MySQL
		if strings.Contains(strings.ToLower(version), "mariadb") {
			ddl = step.MariaDB
		}
		now = time.Now().UTC()
	}
	ddlConn := approvalDDLConn(conn)
	for _, statement := range ddl {
		if _, err := ddlConn.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, collection := range step.Metadata {
		if _, err := conn.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES (?,?,?,?,?)`, collection.Name, collection.Document, collection.Revision, now, now); err != nil {
			return err
		}
	}
	return nil
}

func (step schemaStep) down(ctx context.Context, conn migration.Conn) error {
	for index := len(step.Tables) - 1; index >= 0; index-- {
		table := step.Tables[index]
		if approvalOracle(conn) {
			table = relationIdentifier(table)
		}
		if _, err := approvalDDLConn(conn).ExecContext(ctx, "DROP TABLE "+table); err != nil {
			return err
		}
	}
	for _, collection := range step.Metadata {
		if _, err := conn.ExecContext(ctx, `DELETE FROM __nocobase_collection_metadata WHERE name=?`, collection.Name); err != nil {
			return err
		}
	}
	return nil
}

func alterApprovalCollection(table, field, fieldType string, step schemaStep, add bool, data migration.Action) migration.Action {
	return func(ctx context.Context, conn migration.Conn) error {
		action := "DROP COLUMN " + field
		if add {
			action = "ADD COLUMN " + field + " " + fieldType
		}
		ddl := []string{"ALTER TABLE " + table + " " + action}
		if approvalOracle(conn) {
			if add {
				ddl = step.Oracle
			} else {
				ddl = []string{"ALTER TABLE " + relationIdentifier(table) + " DROP COLUMN " + relationIdentifier(field)}
			}
		}
		for _, statement := range ddl {
			if _, err := approvalDDLConn(conn).ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		postgres, err := migrationPostgres(ctx, conn)
		if err != nil {
			return err
		}
		var now any = time.Now().UTC().UnixMilli()
		if postgres || approvalMySQL(conn) || approvalOracle(conn) {
			now = time.Now().UTC()
		}
		for _, collection := range step.Metadata {
			if approvalTable(collection.Name) != table {
				continue
			}
			if _, err := conn.ExecContext(ctx, `UPDATE __nocobase_collection_metadata SET document=?,revision=revision+1,updated_at=? WHERE name=?`, collection.Document, now, collection.Name); err != nil {
				return err
			}
		}
		if data != nil {
			return data(ctx, conn)
		}
		return nil
	}
}

func approvalTable(name string) string {
	var table strings.Builder
	for _, ch := range name {
		if ch >= 'A' && ch <= 'Z' {
			table.WriteByte('_')
			ch += 'a' - 'A'
		}
		table.WriteRune(ch)
	}
	return table.String()
}

func backfillPluginSource(ctx context.Context, conn migration.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT id,CAST(ext AS text) FROM approval_flow_documents WHERE ext IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make(map[int64]string)
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var ext struct{ PluginStart struct{ Source string } }
		if err := decodeStoredJSON(raw, &ext); err != nil {
			return err
		}
		if ext.PluginStart.Source != "" {
			values[id] = ext.PluginStart.Source
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, source := range values {
		if _, err := conn.ExecContext(ctx, `UPDATE approval_flow_documents SET plugin_source=? WHERE id=?`, source, id); err != nil {
			return err
		}
	}
	return nil
}

const grantsMigration = "202612230001_approval_settings_page_access"

type grantJournal struct {
	Table  string                     `json:"table"`
	ID     string                     `json:"id"`
	Before map[string]json.RawMessage `json:"before"`
	After  map[string]json.RawMessage `json:"after"`
}

func sha(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func migrateApprovalGrants(ctx context.Context, conn migration.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT id,key,CAST(grants AS text) FROM authorization_permission_sets ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type pending struct{ id, key, raw string }
	var candidates []pending
	for rows.Next() {
		var item pending
		if err := rows.Scan(&item.id, &item.key, &item.raw); err != nil {
			return err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	keyTable, err := hasApprovalMigrationTable(ctx, conn, "api_key_system_keys")
	if err != nil {
		return err
	}
	for _, item := range candidates {
		var prior []authorization.Grant
		if err := decodeStoredJSON(item.raw, &prior); err != nil {
			return err
		}
		if len(prior) == 0 {
			continue
		}
		var systemKey int
		if identity, ok := strings.CutPrefix(item.key, "system-key-"); ok && keyTable {
			if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM api_key_system_keys WHERE identity_id=?`, identity).Scan(&systemKey); err != nil {
				return err
			}
		}
		after := approvalGrants(prior, systemKey != 0)
		if reflect.DeepEqual(prior, after) {
			continue
		}
		raw, err := json.Marshal(after)
		if err != nil {
			return err
		}
		entry := grantJournal{Table: "authorizationPermissionSets", ID: item.id, Before: map[string]json.RawMessage{"grants": json.RawMessage(item.raw)}, After: map[string]json.RawMessage{"grants": raw}}
		if err := writeGrantJournal(ctx, conn, entry); err != nil {
			return err
		}
	}
	return migrateApprovalCredentials(ctx, conn)
}

func approvalGrants(grants []authorization.Grant, systemKey bool) []authorization.Grant {
	moves := make(map[string]bool)
	changes := false
	for _, grant := range grants {
		if grant.Resource.Type == "approvalFlows" && (grant.Resource.ID == "approvalFlows.flows" || grant.Resource.ID == "approvalFlows.documents") {
			moves[grant.Resource.ID] = true
			changes = true
		}
		if systemKey && grant.Resource.Type == "page" {
			changes = true
		}
		if !systemKey && grant.Resource.Type == "resource" {
			for _, entry := range grant.Actions {
				if needsApprovalPage(grant.Resource.ID, entry.Action) {
					changes = true
				}
			}
		}
	}
	if !changes {
		return grants
	}
	result := make([]authorization.Grant, 0, len(grants)+1)
	groups := make(map[authorization.Resource]int)
	appendAction := func(resource authorization.Resource, action authorization.GrantAction) {
		index, exists := groups[resource]
		if !exists {
			index = len(result)
			groups[resource] = index
			result = append(result, authorization.Grant{Resource: resource})
		}
		for _, existing := range result[index].Actions {
			if reflect.DeepEqual(existing, action) {
				return
			}
		}
		result[index].Actions = append(result[index].Actions, action)
	}
	for _, grant := range grants {
		resource := grant.Resource
		if moves[resource.ID] && resource.Type == "approvalFlows" {
			resource.Type = "resource"
		}
		if systemKey && resource.Type == "page" {
			continue
		}
		for _, action := range grant.Actions {
			appendAction(resource, action)
			if !systemKey && resource.Type == "resource" && needsApprovalPage(resource.ID, action.Action) {
				appendAction(authorization.Resource{Type: "page", ID: "settings.approvals"}, authorization.GrantAction{Action: "access"})
			}
		}
	}
	return result
}

func needsApprovalPage(resource, action string) bool {
	return resource == flowsResource && action == "view" || resource == documentsResource && (action == "view" || action == "handover")
}

func restoreApprovalGrants(ctx context.Context, conn migration.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT key,CAST(value AS text) FROM approval_flow_authorization_journal WHERE key LIKE ? ORDER BY key`, "authz-"+sha(grantsMigration)[:32]+"-%")
	if err != nil {
		return err
	}
	defer rows.Close()
	type keyedEntry struct {
		key   string
		entry grantJournal
	}
	var entries []keyedEntry
	for rows.Next() {
		var item keyedEntry
		var raw string
		if err := rows.Scan(&item.key, &raw); err != nil {
			return err
		}
		if err := decodeStoredJSON(raw, &item.entry); err != nil {
			return err
		}
		entries = append(entries, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, item := range entries {
		if err := validateGrantJournal(ctx, conn, item.key, item.entry); err != nil {
			return err
		}
		if err := patchGrantFields(ctx, conn, item.entry.Table, item.entry.ID, item.entry.Before); err != nil {
			return err
		}
	}
	return nil
}
