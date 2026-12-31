package tableviews

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"nocobase.local/server/internal/migration"
)

const viewsDocument = `{"version":1,"name":"tableViews","fields":{"id":{"type":"string"},"tableKey":{"type":"string"},"name":{"type":"string"},"scope":{"type":"string"},"ownerId":{"type":"string"},"audience":{"type":"json"},"config":{"type":"json"},"sort":{"type":"integer"},"isDefault":{"type":"boolean"},"createdAt":{"type":"datetimeTz"},"updatedAt":{"type":"datetimeTz"}}}`
const markedDocument = `{"version":1,"name":"tableViewSettingsMarked","fields":{"id":{"type":"string"}}}`
const metadata = `"__nocobase_collection_metadata"`
const metadataCache = `"__nocobase_collection_metadata_cache_8f1e6afc"`
const regularIndex = `"ix_table_views_table_scope_owner"`
const uniqueIndex = `"uq_table_views_table_scope_owner"`
const indexColumns = `("table_key", "scope", "owner_id")`

// Migrations returns the stock migrations with source and legacy artifact checksums.
func Migrations() []migration.Migration {
	return []migration.Migration{
		task("202611240002_create_table_views", "3eb263db111ecf1dba9bd1fb6e76d45baea27c3aa60234e7ab9cd11d0d30908c", "7f8ce9317a6bdd9b6af59b8e972213169dc342be3668a67a19e930ba95b0e888", createViews, dropViews),
		task("202612010001_table_view_personal_settings", "673b2089c6e40706ac379163448f522a76f5d73e9221196fb1480dcc5c9682ee", "27dc3321c689a625bdc6836a6133df0cd023b92bbfea246a82ed2e3ff367b9f8", markPersonal, unmarkPersonal),
		task("202612030001_table_views_one_per_person", "b4499c21983adf18c6fa88a6868099d0f91ac7dd11c232a3ed2447d7711cfd1c", "19797786effbdd30184f6617f71aae2c8db6027e08f87b854a13ed236320a218", onePerPerson, removeUnique),
	}
}

func task(name, checksum, legacy string, up, down migration.Action) migration.Migration {
	return migration.Migration{Source: migration.Source{PackageName: PackageName, Name: name, Checksum: checksum, LegacyChecksum: legacy}, Up: up, Down: down}
}

// The migration callback wraps the driver connection. PostgreSQL returns a bool
// for this expression while SQLite stores booleans as integers.
func isPostgres(ctx context.Context, db migration.Conn) (bool, error) {
	if isOracle(db) {
		return true, nil
	}
	var value any
	err := db.QueryRowContext(ctx, `SELECT TRUE`).Scan(&value)
	_, postgres := value.(bool)
	return postgres, err
}

func isOracle(db migration.Conn) bool {
	conn, ok := db.(interface{ IsOracle() bool })
	return ok && conn.IsOracle()
}

func isMySQL(db migration.Conn) bool {
	conn, ok := db.(interface{ IsMySQL() bool })
	return ok && conn.IsMySQL()
}

func run(ctx context.Context, db migration.Conn, commands ...string) error {
	for _, command := range commands {
		if _, err := db.ExecContext(ctx, command); err != nil {
			return err
		}
	}
	return nil
}

func createViews(ctx context.Context, db migration.Conn) error {
	if isOracle(db) {
		if err := run(ctx, db,
			`create table "table_views" ("id" varchar2(64) not null, "table_key" varchar2(128) not null, "name" varchar2(100) not null, "scope" varchar2(16) not null, "owner_id" varchar2(64) not null, "audience" varchar2(4000) null check ("audience" is json), "config" varchar2(4000) not null check ("config" is json), "sort" number(10, 0) default '0' not null, "is_default" number(1, 0) default '0' not null check ("is_default" in ('0', '1')), "created_at" timestamp(3) with time zone not null, "updated_at" timestamp(3) with time zone not null)`,
			`alter table "table_views" add constraint "pk_table_views" primary key ("id")`,
			`create index "ix_table_views_table_scope_owner" on "table_views" ("table_key", "scope", "owner_id")`,
		); err != nil {
			return err
		}
		return putDocument(ctx, db, "tableViews", viewsDocument)
	}
	postgres, err := isPostgres(ctx, db)
	if err != nil {
		return err
	}
	instant, boolDefault, metadataTime := "text", "'0'", "datetime"
	var tableOptions string
	if postgres {
		instant, boolDefault, metadataTime = "timestamp(3) with time zone", "false", "timestamp with time zone"
	} else if isMySQL(db) {
		instant, boolDefault = "datetime(3)", "false"
		tableOptions = " ENGINE=InnoDB DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"
	}
	if err := run(ctx, db,
		`CREATE TABLE "table_views" (
			"id" varchar(64) NOT NULL, "table_key" varchar(128) NOT NULL, "name" varchar(100) NOT NULL,
			"scope" varchar(16) NOT NULL, "owner_id" varchar(64) NOT NULL, "audience" json, "config" json NOT NULL,
			"sort" integer NOT NULL DEFAULT 0, "is_default" boolean NOT NULL DEFAULT `+boolDefault+`,
			created_at `+instant+` NOT NULL, "updated_at" `+instant+` NOT NULL,
			CONSTRAINT pk_table_views PRIMARY KEY ("id"))`+tableOptions,
		`CREATE INDEX `+regularIndex+` ON "table_views" `+indexColumns,
		`CREATE TABLE IF NOT EXISTS `+metadata+` (
			name varchar(191) PRIMARY KEY, document text NOT NULL, revision bigint NOT NULL,
			created_at `+metadataTime+` NOT NULL, "updated_at" `+metadataTime+` NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS `+metadataCache+` (
			id integer PRIMARY KEY, version varchar(36) NOT NULL,
			schema_seq bigint NOT NULL DEFAULT 0, schema_changes bigint NOT NULL DEFAULT 0)`,
	); err != nil {
		return err
	}
	return putDocument(ctx, db, "tableViews", viewsDocument)
}

func dropViews(ctx context.Context, db migration.Conn) error {
	if err := run(ctx, db, `DROP TABLE "table_views"`); err != nil {
		return err
	}
	return removeDocument(ctx, db, "tableViews")
}

func putDocument(ctx context.Context, db migration.Conn, name, document string) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO `+metadata+` ("name", "document", "revision", "created_at", "updated_at")
		VALUES (?, ?, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, name, document); err != nil {
		return err
	}
	return changeMetadataVersion(ctx, db)
}

func removeDocument(ctx context.Context, db migration.Conn, name string) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM `+metadata+` WHERE "name" = ?`, name); err != nil {
		return err
	}
	return changeMetadataVersion(ctx, db)
}

func changeMetadataVersion(ctx context.Context, db migration.Conn) error {
	version := uuid.NewString()
	if isOracle(db) {
		_, err := db.ExecContext(ctx, `MERGE INTO `+metadataCache+` c USING (SELECT ? v FROM dual) x ON (c."id" = 1)
			WHEN MATCHED THEN UPDATE SET c."version" = x.v WHEN NOT MATCHED THEN INSERT ("id", "version") VALUES (1, x.v)`, version)
		return err
	}
	if isMySQL(db) {
		_, err := db.ExecContext(ctx, `INSERT INTO `+metadataCache+` ("id", version) VALUES (1, ?)
			ON DUPLICATE KEY UPDATE version = ?`, version, version)
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO `+metadataCache+` ("id", version, schema_seq) VALUES (1, ?, 1)
		ON CONFLICT ("id") DO UPDATE SET version = excluded.version, schema_seq = `+metadataCache+`.schema_seq + 1`, version)
	return err
}

type legacyView struct {
	id, table, scope, owner string
	isDefault               bool
	updated                 time.Time
}

type legacyGroup struct{ table, scope, owner string }

func (row legacyView) group() legacyGroup {
	owner := row.owner
	if row.scope == defaultScope {
		owner = Everyone
	}
	return legacyGroup{row.table, row.scope, owner}
}

func readLegacy(ctx context.Context, db migration.Conn, personalOnly bool) ([]legacyView, error) {
	const all = `SELECT "id", "table_key", "scope", "owner_id", "is_default", "updated_at" FROM "table_views"`
	query := all
	if personalOnly {
		query += ` WHERE "scope" = 'personal'`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []legacyView
	for rows.Next() {
		var row legacyView
		var flag, updated any
		if err := rows.Scan(&row.id, &row.table, &row.scope, &row.owner, &flag, &updated); err != nil {
			return nil, err
		}
		if value, ok := flag.([]byte); ok {
			flag = string(value)
		}
		row.isDefault = flag == true || flag == int64(1) || flag == float64(1) || flag == "1" || flag == "true"
		row.updated, err = readInstant(updated)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func newer(order *collate.Collator, candidate, previous legacyView) bool {
	return previous.id == "" || candidate.updated.After(previous.updated) ||
		candidate.updated.Equal(previous.updated) && order.CompareString(candidate.id, previous.id) < 0
}

func markPersonal(ctx context.Context, db migration.Conn) error {
	markedType := "varchar(64)"
	trueValue := "TRUE"
	if isOracle(db) {
		markedType, trueValue = "varchar2(64)", "1"
	}
	if err := run(ctx, db, `CREATE TABLE "table_view_settings_marked" (
		"id" `+markedType+` NOT NULL, CONSTRAINT "pk_table_view_settings_marked" PRIMARY KEY ("id"))`); err != nil {
		return err
	}
	if err := putDocument(ctx, db, "tableViewSettingsMarked", markedDocument); err != nil {
		return err
	}
	rows, err := readLegacy(ctx, db, true)
	if err != nil {
		return err
	}
	order := collate.New(language.English)
	winners := make(map[legacyGroup]legacyView)
	for _, row := range rows {
		group := row.group()
		previous := winners[group]
		if !previous.isDefault && (row.isDefault || newer(order, row, previous)) {
			winners[group] = row
		}
	}
	for _, row := range winners {
		if !row.isDefault {
			if _, err := db.ExecContext(ctx, `UPDATE "table_views" SET "is_default" = `+trueValue+` WHERE "id" = ?`, row.id); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO "table_view_settings_marked" ("id") VALUES (?)`, row.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func unmarkPersonal(ctx context.Context, db migration.Conn) error {
	falseValue := "FALSE"
	if isOracle(db) {
		falseValue = "0"
	}
	if err := run(ctx, db,
		`UPDATE "table_views" SET "is_default" = `+falseValue+` WHERE "id" IN (SELECT "id" FROM "table_view_settings_marked")`,
		`DROP TABLE "table_view_settings_marked"`,
	); err != nil {
		return err
	}
	return removeDocument(ctx, db, "tableViewSettingsMarked")
}

func onePerPerson(ctx context.Context, db migration.Conn) error {
	if err := run(ctx, db, `DELETE FROM "table_views" WHERE "scope" NOT IN ('personal', 'default')`); err != nil {
		return err
	}
	rows, err := readLegacy(ctx, db, false)
	if err != nil {
		return err
	}
	order := collate.New(language.English)
	winners := make(map[legacyGroup]legacyView)
	for _, row := range rows {
		group := row.group()
		if (row.scope == defaultScope || row.isDefault) && newer(order, row, winners[group]) {
			winners[group] = row
		}
	}
	var deleted, normalized []string
	for _, row := range rows {
		if winners[row.group()].id != row.id {
			deleted = append(deleted, row.id)
		} else if row.scope == defaultScope && row.owner != Everyone {
			normalized = append(normalized, row.id)
		}
	}
	if err := updateByIDs(ctx, db, `DELETE FROM "table_views" WHERE "id" IN `, deleted); err != nil {
		return err
	}
	if err := updateByIDs(ctx, db, `UPDATE "table_views" SET "owner_id" = '*' WHERE "id" IN `, normalized); err != nil {
		return err
	}
	if isMySQL(db) {
		if err := run(ctx, db, `ALTER TABLE "table_views" DROP INDEX `+regularIndex+`, ADD UNIQUE INDEX `+uniqueIndex+` `+indexColumns); err != nil {
			return err
		}
		return changeMetadataVersion(ctx, db)
	}
	postgres, err := isPostgres(ctx, db)
	if err != nil {
		return err
	}
	unique := `CREATE UNIQUE INDEX ` + uniqueIndex + ` ON "table_views" ` + indexColumns
	if postgres {
		unique = `ALTER TABLE "table_views" ADD CONSTRAINT ` + uniqueIndex + ` UNIQUE ` + indexColumns
	}
	if err := run(ctx, db, `DROP INDEX `+regularIndex, unique); err != nil {
		return err
	}
	return updateUniqueMetadata(ctx, db, true)
}

func updateUniqueMetadata(ctx context.Context, db migration.Conn, unique bool) error {
	if isOracle(db) {
		document := viewsDocument
		if unique {
			document = strings.TrimSuffix(document, "}") + `,"relations":{}}`
		}
		if _, err := db.ExecContext(ctx, `UPDATE `+metadata+` SET "document"=?, "revision"="revision"+1, "updated_at"=CURRENT_TIMESTAMP WHERE "name"='tableViews'`, document); err != nil {
			return err
		}
	}
	return changeMetadataVersion(ctx, db)
}

func updateByIDs(ctx context.Context, db migration.Conn, command string, ids []string) error {
	const batchSize = 200
	for start := 0; start < len(ids); start += batchSize {
		chunk := ids[start:min(start+batchSize, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := db.ExecContext(ctx, command+`(?`+strings.Repeat(`, ?`, len(chunk)-1)+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func removeUnique(ctx context.Context, db migration.Conn) error {
	if isMySQL(db) {
		if err := run(ctx, db, `ALTER TABLE "table_views" DROP INDEX `+uniqueIndex+`, ADD INDEX `+regularIndex+` `+indexColumns); err != nil {
			return err
		}
		return changeMetadataVersion(ctx, db)
	}
	postgres, err := isPostgres(ctx, db)
	if err != nil {
		return err
	}
	drop := `DROP INDEX ` + uniqueIndex
	if postgres {
		drop = `ALTER TABLE "table_views" DROP CONSTRAINT ` + uniqueIndex
	}
	if err := run(ctx, db, drop, `CREATE INDEX `+regularIndex+` ON "table_views" `+indexColumns); err != nil {
		return err
	}
	return updateUniqueMetadata(ctx, db, false)
}
