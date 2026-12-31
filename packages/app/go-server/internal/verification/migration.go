package verification

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/migration"
)

const PackageName = "@nocobase/app-plugin-verification"

// Migrations declares the optional verification schema. The host decides when to run it.
func Migrations() []migration.Migration {
	return []migration.Migration{{
		Source: migration.Source{PackageName: PackageName, Name: "202611250001_verification_create_tables", Checksum: "a15288fd468e7a73480754f3c00c8a7ade14bf1defab8ac1030d7f95afe8f922"},
		Up:     install, Down: uninstall,
	}}
}

var collections = []struct{ name, table, metadata string }{
	{"userPhones", "user_phones", `{"version":1,"name":"userPhones","optimisticLock":{"field":"version","strategy":"increment"},"fields":{"userId":{"type":"string"},"phone":{"type":"string"},"bindingId":{"type":"string"},"verifiedAt":{"type":"datetimeTz"},"version":{"type":"integer"}},"relations":{"user":{"type":"belongsTo","target":"user","targetKey":"id","foreignKey":"userId"}}}`},
	{"verificationCodes", "verification_codes", `{"version":1,"name":"verificationCodes","optimisticLock":{"field":"version","strategy":"increment"},"fields":{"id":{"type":"string"},"challengeId":{"type":"string"},"sentAt":{"type":"datetimeTz"},"codeHash":{"type":"string"},"keyVersion":{"type":"integer"},"attempts":{"type":"integer"},"expiresAt":{"type":"datetimeTz"},"version":{"type":"integer"}}}`},
	{"verificationNumberLimits", "verification_number_limits", `{"version":1,"name":"verificationNumberLimits","optimisticLock":{"field":"version","strategy":"increment"},"fields":{"id":{"type":"string"},"sentAt":{"type":"datetimeTz"},"windowStartedAt":{"type":"datetimeTz"},"windowCount":{"type":"integer"},"version":{"type":"integer"}}}`},
	{"verificationStepUpTokens", "verification_step_up_tokens", `{"version":1,"name":"verificationStepUpTokens","optimisticLock":{"field":"version","strategy":"increment"},"fields":{"id":{"type":"string"},"userId":{"type":"string"},"bindingId":{"type":"string"},"tokenHash":{"type":"string"},"expiresAt":{"type":"datetimeTz"},"version":{"type":"integer"}},"relations":{"owner":{"type":"belongsTo","target":"user","targetKey":"id","foreignKey":"userId"}}}`},
}

var schema = []string{
	`CREATE TABLE user_phones (
  user_id varchar(64) NOT NULL, phone varchar(16) NOT NULL, binding_id varchar(36) NOT NULL,
  verified_at DATETIME_TZ NOT NULL, version integer NOT NULL DEFAULT '1',
  CONSTRAINT fk_user_phones_user_id_user FOREIGN KEY (user_id) REFERENCES "user" (id) ON DELETE CASCADE,
  CONSTRAINT idx_user_phones_user_id PRIMARY KEY (user_id)
 )`,
	`CREATE UNIQUE INDEX idx_user_phones_phone ON user_phones (phone)`,
	`CREATE TABLE verification_codes (
  id varchar(64) NOT NULL, challenge_id varchar(36) NOT NULL, sent_at DATETIME_TZ NOT NULL,
  code_hash varchar(64), key_version integer NOT NULL, attempts integer NOT NULL,
  expires_at DATETIME_TZ NOT NULL, version integer NOT NULL DEFAULT '1',
  CONSTRAINT idx_verification_codes_id PRIMARY KEY (id)
 )`,
	`CREATE INDEX idx_verification_codes_expires_at ON verification_codes (expires_at)`,
	`CREATE TABLE verification_number_limits (
  id varchar(64) NOT NULL, sent_at DATETIME_TZ NOT NULL, window_started_at DATETIME_TZ NOT NULL,
  window_count integer NOT NULL, version integer NOT NULL DEFAULT '1',
  CONSTRAINT idx_verification_number_limits_id PRIMARY KEY (id)
 )`,
	`CREATE INDEX idx_verification_number_limits_sent_at ON verification_number_limits (sent_at)`,
	`CREATE TABLE verification_step_up_tokens (
  id varchar(64) NOT NULL, user_id varchar(64) NOT NULL, binding_id varchar(36) NOT NULL,
  token_hash varchar(64), expires_at DATETIME_TZ NOT NULL, version integer NOT NULL DEFAULT '1',
  CONSTRAINT fk_verification_step_up_tokens_user_id_user FOREIGN KEY (user_id) REFERENCES "user" (id) ON DELETE CASCADE,
  CONSTRAINT idx_verification_step_up_tokens_id PRIMARY KEY (id)
 )`,
	`CREATE INDEX idx_verification_step_up_tokens_user_id ON verification_step_up_tokens (user_id)`,
	`CREATE INDEX idx_verification_step_up_tokens_expires_at ON verification_step_up_tokens (expires_at)`,
}

var oracleSchema = []string{
	`create table "user_phones" ("user_id" varchar2(64) not null, "phone" varchar2(16) not null, "binding_id" varchar2(36) not null, "verified_at" timestamp(3) with time zone not null, "version" number(10, 0) default '1' not null)`,
	`alter table "user_phones" add constraint "idx_user_phones_user_id" primary key ("user_id")`,
	`alter table "user_phones" add constraint "idx_user_phones_phone" unique ("phone")`,
	`alter table "user_phones" add constraint "fk_user_phones_user_id_user" foreign key ("user_id") references "user" ("id") on delete CASCADE`,
	`create table "verification_codes" ("id" varchar2(64) not null, "challenge_id" varchar2(36) not null, "sent_at" timestamp(3) with time zone not null, "code_hash" varchar2(64) null, "key_version" number(10, 0) not null, "attempts" number(10, 0) not null, "expires_at" timestamp(3) with time zone not null, "version" number(10, 0) default '1' not null)`,
	`alter table "verification_codes" add constraint "idx_verification_codes_id" primary key ("id")`,
	`create index "idx_verification_codes_expires_at" on "verification_codes" ("expires_at")`,
	`create table "verification_number_limits" ("id" varchar2(64) not null, "sent_at" timestamp(3) with time zone not null, "window_started_at" timestamp(3) with time zone not null, "window_count" number(10, 0) not null, "version" number(10, 0) default '1' not null)`,
	`alter table "verification_number_limits" add constraint "idx_verification_number_limits_id" primary key ("id")`,
	`create index "idx_verification_number_limits_sent_at" on "verification_number_limits" ("sent_at")`,
	`create table "verification_step_up_tokens" ("id" varchar2(64) not null, "user_id" varchar2(64) not null, "binding_id" varchar2(36) not null, "token_hash" varchar2(64) null, "expires_at" timestamp(3) with time zone not null, "version" number(10, 0) default '1' not null)`,
	`alter table "verification_step_up_tokens" add constraint "idx_verification_step_up_tokens_id" primary key ("id")`,
	`alter table "verification_step_up_tokens" add constraint "fk_verification_step_up_tokens_user_id_user" foreign key ("user_id") references "user" ("id") on delete CASCADE`,
	`create index "idx_verification_step_up_tokens_user_id" on "verification_step_up_tokens" ("user_id")`,
	`create index "idx_verification_step_up_tokens_expires_at" on "verification_step_up_tokens" ("expires_at")`,
}

func oracleMigration(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsOracle() bool })
	return ok && dialect.IsOracle()
}

func install(ctx context.Context, conn migration.Conn) error {
	if oracleMigration(conn) {
		for _, statement := range oracleSchema {
			if _, err := conn.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		for _, collection := range collections {
			if _, err := conn.ExecContext(ctx, `INSERT INTO "__nocobase_collection_metadata" ("name","document","revision","created_at","updated_at") VALUES (?,?,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, collection.name, collection.metadata); err != nil {
				return fmt.Errorf("record verification collection %q: %w", collection.name, err)
			}
		}
		return invalidateSchema(ctx, conn)
	}
	datetimeType := "text"
	var now any = time.Now().UnixMilli()
	userIDType := "varchar(64)"
	if mysqlMigration(conn) {
		var charset, collation string
		if err := conn.QueryRowContext(ctx, `SELECT character_set_name, collation_name FROM information_schema.columns
			WHERE table_schema = DATABASE() AND table_name = 'user' AND column_name = 'id'`).Scan(&charset, &collation); err != nil {
			return err
		}
		userIDType += " CHARACTER SET " + charset + " COLLATE " + collation
		datetimeType, now = "datetime(3)", time.Now().UTC()
	} else {
		var current any
		if err := conn.QueryRowContext(ctx, `SELECT CURRENT_TIMESTAMP`).Scan(&current); err != nil {
			return err
		}
		// PostgreSQL reports a native UTC timestamp, whereas SQLite reports text.
		if timestamp, ok := current.(time.Time); ok {
			datetimeType, now = "timestamp(3) with time zone", timestamp
		}
	}
	types := strings.NewReplacer("DATETIME_TZ", datetimeType, "user_id varchar(64)", "user_id "+userIDType)
	for _, statement := range schema {
		if _, err := conn.ExecContext(ctx, types.Replace(statement)); err != nil {
			return err
		}
	}
	for _, collection := range collections {
		if _, err := conn.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata (name,document,revision,created_at,updated_at) VALUES (?,?,1,?,?)`, collection.name, collection.metadata, now, now); err != nil {
			return fmt.Errorf("record verification collection %q: %w", collection.name, err)
		}
	}
	return invalidateSchema(ctx, conn)
}

func uninstall(ctx context.Context, conn migration.Conn) error {
	for index := len(collections) - 1; index >= 0; index-- {
		collection := collections[index]
		if _, err := conn.ExecContext(ctx, `DROP TABLE "`+collection.table+`"`); err != nil {
			return err
		}
	}
	for _, collection := range collections {
		if _, err := conn.ExecContext(ctx, `DELETE FROM "__nocobase_collection_metadata" WHERE "name"=?`, collection.name); err != nil {
			return err
		}
	}
	return invalidateSchema(ctx, conn)
}

func mysqlMigration(conn migration.Conn) bool {
	dialect, ok := conn.(interface{ IsMySQL() bool })
	return ok && dialect.IsMySQL()
}

func invalidateSchema(ctx context.Context, conn migration.Conn) error {
	version, err := uuid.NewRandom()
	if err != nil {
		return err
	}
	if oracleMigration(conn) {
		_, err = conn.ExecContext(ctx, `MERGE INTO "__nocobase_collection_metadata_cache_8f1e6afc" c USING (SELECT 1 AS id, ? AS version FROM dual) v
			ON (c."id"=v.id) WHEN MATCHED THEN UPDATE SET c."version"=v.version WHEN NOT MATCHED THEN INSERT ("id","version") VALUES (v.id,v.version)`, version.String())
		return err
	}
	if mysqlMigration(conn) {
		_, err = conn.ExecContext(ctx, `INSERT INTO __nocobase_collection_metadata_cache_8f1e6afc (id, version) VALUES (1, ?)
			ON DUPLICATE KEY UPDATE version = ?`, version.String(), version.String())
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE __nocobase_collection_metadata_cache_8f1e6afc SET version=?,schema_seq=schema_seq+1 WHERE id=1`, version.String())
	return err
}
