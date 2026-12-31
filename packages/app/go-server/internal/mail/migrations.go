package mail

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"nocobase.local/server/internal/migration"
)

// DDL and managed metadata extracted from the original collection builder.
//
//go:embed migrations.json
var migrationData []byte

//go:embed migrations.mysql.json
var mysqlMigrationData []byte

// Oracle needs a copy for the VARCHAR2-to-CLOB change. The unique indexes
// for optional provider identifiers omit rows whose identifier is NULL.
//
//go:embed migrations.oracle.json
var oracleMigrationData []byte

var oracleMigrations = func() map[string]struct{ Up, Down []string } {
	var entries map[string]struct{ Up, Down []string }
	if err := json.Unmarshal(oracleMigrationData, &entries); err != nil {
		panic(err)
	}
	return entries
}()

var mysqlMigrations = func() map[string]struct{ Up, Down []string } {
	var entries map[string]struct{ Up, Down []string }
	if err := json.Unmarshal(mysqlMigrationData, &entries); err != nil {
		panic(err)
	}
	return entries
}()

type schemaChange struct {
	Name, Hash                                     string
	SQLiteUp, SQLiteDown, PostgresUp, PostgresDown []string
	MetadataUp, MetadataDown                       map[string]json.RawMessage
}

func Migrations() []migration.Migration {
	var schema []schemaChange
	if err := json.Unmarshal(migrationData, &schema); err != nil {
		panic(err)
	}
	out := make([]migration.Migration, 0, len(schema))
	for _, change := range schema {
		out = append(out, migration.Migration{
			Source: migration.Source{PackageName: "@nocobase/app-plugin-mail", Name: change.Name, Checksum: change.Hash},
			Up:     func(ctx context.Context, conn migration.Conn) error { return applyMigration(ctx, conn, change, true) },
			Down:   func(ctx context.Context, conn migration.Conn) error { return applyMigration(ctx, conn, change, false) },
		})
	}
	return out
}

func applyMigration(ctx context.Context, conn migration.Conn, change schemaChange, up bool) error {
	dialect, oracle := conn.(interface{ IsOracle() bool })
	oracle = oracle && dialect.IsOracle()
	var postgres, mysql bool
	if !oracle {
		var version string
		versionErr := conn.QueryRowContext(ctx, `SELECT version()`).Scan(&version)
		postgres = strings.HasPrefix(version, "PostgreSQL ")
		mysql = versionErr == nil && !postgres
	}
	data := wrapMailConn(conn, oracle)
	statements, docs := change.SQLiteUp, change.MetadataUp
	if postgres {
		statements = change.PostgresUp
	}
	if !up {
		statements, docs = change.SQLiteDown, change.MetadataDown
		if postgres {
			statements = change.PostgresDown
		}
		if strings.HasPrefix(change.Name, "202610250001") {
			for _, table := range strings.Fields("mail_messages mail_message_folders mail_message_labels mail_message_participants mail_sync_tombstones mail_draft_states mail_submissions mail_outbound_attachments mail_sync_states mail_sync_runs mail_outbox mail_push_pending mail_account_removals mail_message_imap_locations") {
				row, err := readOne(ctx, data, "SELECT 1 AS present FROM "+table+" LIMIT 1")
				if err != nil {
					return err
				}
				if row != nil {
					return fmt.Errorf("cannot remove IMAP message locations while %s contains data", table)
				}
			}
		}
		if strings.HasPrefix(change.Name, "202612130002") {
			if err := migrateGrants(ctx, data, postgres, mysql, false); err != nil {
				return err
			}
		}
	}
	if mysql {
		entry, ok := mysqlMigrations[change.Name]
		if !ok {
			return fmt.Errorf("missing MySQL mail migration %s", change.Name)
		}
		statements = entry.Up
		if !up {
			statements = entry.Down
		}
	}
	if oracle {
		entry, ok := oracleMigrations[change.Name]
		if !ok {
			return fmt.Errorf("missing Oracle mail migration %s", change.Name)
		}
		statements = entry.Up
		if !up {
			statements = entry.Down
		}
	}
	for _, statement := range statements {
		var err error
		if table, ok := strings.CutPrefix(statement, `CREATE TABLE "mail_rebuild_`); ok {
			table, _, _ = strings.Cut(table, `"`)
			err = rebuildMailTable(ctx, conn, table, statement)
		} else {
			_, err = conn.ExecContext(ctx, statement)
		}
		if err != nil {
			return fmt.Errorf("mail schema %s: %w", change.Name, err)
		}
	}
	for name, document := range docs {
		if string(document) == "null" {
			if _, err := data.ExecContext(ctx, `DELETE FROM __nocobase_collection_metadata WHERE name=?`, name); err != nil {
				return err
			}
			continue
		}
		if _, err := data.ExecContext(ctx, upsertSQL(mysql, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at)
   VALUES (?,?,1,?,?) ON CONFLICT (name) DO UPDATE SET document=excluded.document,revision=__nocobase_collection_metadata.revision+1,updated_at=excluded.updated_at`), name, string(document), now(), now()); err != nil {
			return err
		}
	}
	if !up {
		return nil
	}
	switch change.Name[:12] {
	case "202609200001":
		return backfillConversations(ctx, data)
	case "202609210001":
		return normalizeFolders(ctx, data)
	case "202610090001":
		return backfillParticipants(ctx, data)
	case "202610250001":
		return backfillLocations(ctx, data)
	case "202612130002":
		return migrateGrants(ctx, data, postgres, mysql, true)
	}
	return nil
}

func rebuildMailTable(ctx context.Context, c migration.Conn, table, ddl string) error {
	var children []string
	switch table {
	case "mail_messages":
		children = []string{"mail_message_folders", "mail_message_labels", "mail_message_participants"}
	case "mail_draft_states":
	default:
		return fmt.Errorf("unknown mail table to rebuild: %s", table)
	}
	if _, err := c.ExecContext(ctx, ddl); err != nil {
		return err
	}
	temporary := "mail_rebuild_" + table
	columns, err := readRows(ctx, c, `PRAGMA table_info("`+temporary+`")`)
	if err != nil {
		return err
	}
	quoted := make([]string, 0, len(columns))
	for _, column := range columns {
		quoted = append(quoted, `"`+strings.ReplaceAll(text(column["name"]), `"`, `""`)+`"`)
	}
	projection := strings.Join(quoted, ",")
	if _, err := c.ExecContext(ctx, `INSERT INTO `+temporary+` (`+projection+`) SELECT `+projection+` FROM `+table); err != nil {
		return err
	}
	// Dropping the old table can cascade into these children while SQLite has foreign keys enabled.
	for _, child := range children {
		if _, err := c.ExecContext(ctx, `CREATE TEMP TABLE mail_preserve_`+child+` AS SELECT * FROM `+child); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM `+child); err != nil {
			return err
		}
	}
	if _, err := c.ExecContext(ctx, `DROP TABLE `+table); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, `ALTER TABLE `+temporary+` RENAME TO `+table); err != nil {
		return err
	}
	for _, child := range children {
		if _, err := c.ExecContext(ctx, `INSERT INTO `+child+` SELECT * FROM mail_preserve_`+child); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DROP TABLE mail_preserve_`+child); err != nil {
			return err
		}
	}
	return nil
}
func backfillConversations(ctx context.Context, c migration.Conn) error {
	rows, err := readRows(ctx, c, `SELECT id,internet_message_id,in_reply_to,"references" FROM mail_messages WHERE provider_conversation_id IS NULL`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var refs []string
		if err := json.Unmarshal([]byte(text(row["references"])), &refs); err != nil {
			return err
		}
		root := firstNonblank(append(refs, text(row["in_reply_to"]), text(row["internet_message_id"]))...)
		if root == "" {
			continue
		}
		if _, err = c.ExecContext(ctx, `UPDATE mail_messages SET provider_conversation_id=? WHERE id=?`, conversationID(root), row["id"]); err != nil {
			return err
		}
	}
	return nil
}

func conversationID(root string) string { return fmt.Sprintf("rfc:%x", sha256.Sum256([]byte(root))) }

func normalizeFolders(ctx context.Context, c migration.Conn) error {
	rows, err := readRows(ctx, c, `SELECT id,provider_folder_id,name FROM mail_folders WHERE type='custom'`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		kind := firstNonblank(coreFolder(text(row["provider_folder_id"])), coreFolder(text(row["name"])))
		if kind != "" {
			if _, err := c.ExecContext(ctx, `UPDATE mail_folders SET type=? WHERE id=?`, kind, row["id"]); err != nil {
				return err
			}
		}
	}
	return nil
}

func coreFolder(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = value[strings.LastIndexAny(value, `\\/.:>`)+1:]
	switch value {
	case "inbox":
		return "inbox"
	case "sent", "sent items", "sent mail", "sent messages":
		return "sent"
	case "draft", "drafts", "draft messages":
		return "drafts"
	case "trash", "deleted", "deleted items", "deleted messages", "bin":
		return "trash"
	case "junk", "junk email", "spam", "bulk mail":
		return "junk"
	case "archive", "archived":
		return "archive"
	}
	return ""
}

func backfillParticipants(ctx context.Context, c migration.Conn) error {
	var after any
	for {
		query := `SELECT id,account_id,sender,recipients FROM mail_messages`
		var args []any
		if after != nil {
			query += ` WHERE id>?`
			args = append(args, after)
		}
		rows, err := readRows(ctx, c, query+` ORDER BY id LIMIT 100`, args...)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := writeParticipants(ctx, c, text(row["id"]), text(row["account_id"]), row["sender"], row["recipients"]); err != nil {
				return err
			}
		}
		after = rows[len(rows)-1]["id"]
	}
}

type locator struct {
	Folder      string
	UIDValidity string
	UID         int64
}

func decodeLocator(providerID string) (locator, error) {
	var result locator
	encoded := strings.TrimPrefix(providerID, "imap:")
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || encoded == providerID || len(providerID) > 500 || base64.RawURLEncoding.EncodeToString(raw) != encoded || json.Unmarshal(raw, &result) != nil {
		return locator{}, fmt.Errorf("invalid IMAP message locator")
	}
	validity, err := strconv.ParseUint(result.UIDValidity, 10, 32)
	if err != nil || validity == 0 || strconv.FormatUint(validity, 10) != result.UIDValidity || result.UID < 1 || result.UID > 4294967295 || result.Folder == "" || len(result.Folder) > 500 || strings.ContainsRune(result.Folder, 0) {
		return locator{}, fmt.Errorf("invalid IMAP message locator")
	}
	return result, nil
}

func backfillLocations(ctx context.Context, c migration.Conn) error {
	rows, err := readRows(ctx, c, `SELECT m.id,m.account_id,a.provider_type,m.provider_message_id,m.provider_draft_message_id,m."read",m.starred,m.received_at,m.created_at,m.updated_at
 FROM mail_messages m LEFT JOIN mail_accounts a ON a.id=m.account_id WHERE m.provider_message_id LIKE 'imap:%' OR m.provider_message_id LIKE 'local-draft:%'`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		id, field := text(row["provider_message_id"]), "imap_id_source"
		if strings.HasPrefix(id, "local-draft:") {
			id = text(row["provider_draft_message_id"])
			field = "provider_draft_message_id_source"
		}
		if !strings.HasPrefix(id, "imap:") {
			continue
		}
		if row["provider_type"] == nil {
			return fmt.Errorf("IMAP message %s has no owning account", row["id"])
		}
		if row["provider_type"] != "imap-smtp" {
			continue
		}
		location, err := decodeLocator(id)
		if err != nil {
			return fmt.Errorf("message %s: %w", row["id"], err)
		}
		if err := insertLocation(ctx, c, false, text(row["account_id"]), text(row["id"]), location, boolean(row["read"]), boolean(row["starred"]), row["received_at"], row["created_at"], row["updated_at"], false); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, "UPDATE mail_messages SET "+field+"='locator' WHERE id=?", row["id"]); err != nil {
			return err
		}
	}
	return nil
}

func insertLocation(ctx context.Context, c sqlWriter, mysql bool, accountID, messageID string, l locator, read, starred bool, received, created, updated any, replace bool) error {
	q := `INSERT INTO mail_message_imap_locations (id,account_id,message_id,provider_folder_id,uid_validity,uid,status,"read",starred,received_at,created_at,updated_at) VALUES (?,?,?,?,?,?,'valid',?,?,?,?,?)`
	if replace && mysql {
		// Referencing the existing message ID keeps a UID tuple bound to its owner.
		q += ` ON DUPLICATE KEY UPDATE status=IF(message_id=VALUES(message_id),'valid',status),
			invalidation_reason=IF(message_id=VALUES(message_id),NULL,invalidation_reason),
			"read"=IF(message_id=VALUES(message_id),VALUES("read"),"read"),
			starred=IF(message_id=VALUES(message_id),VALUES(starred),starred),
			received_at=IF(message_id=VALUES(message_id),VALUES(received_at),received_at),
			updated_at=IF(message_id=VALUES(message_id),VALUES(updated_at),updated_at)`
	} else if replace {
		q += ` ON CONFLICT (account_id,provider_folder_id,uid_validity,uid) DO UPDATE SET status='valid',invalidation_reason=NULL,"read"=excluded."read",starred=excluded.starred,received_at=excluded.received_at,updated_at=excluded.updated_at WHERE mail_message_imap_locations.message_id=excluded.message_id`
	}
	result, err := c.ExecContext(ctx, q, newID(), accountID, messageID, l.Folder, l.UIDValidity, l.UID, read, starred, received, created, updated)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 || mysql && n == 2 {
		return err
	}
	if mysql && replace {
		var owner string
		if err := c.QueryRowContext(ctx, `SELECT message_id FROM mail_message_imap_locations WHERE account_id=? AND provider_folder_id=? AND uid_validity=? AND uid=? FOR UPDATE`, accountID, l.Folder, l.UIDValidity, l.UID).Scan(&owner); err != nil {
			return err
		}
		if owner == messageID {
			return nil
		}
	}
	return fmt.Errorf("IMAP location already belongs to a different message")
}
