package messagebroker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"
)

const oracleDatabaseName = `SYS_CONTEXT('USERENV', 'DB_UNIQUE_NAME') || '/' || SYS_CONTEXT('USERENV', 'CON_NAME') || '/' || SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA')`

func (b *Broker) installOracle(ctx context.Context) error {
	// The outbox and inbox can already exist in a stock schema. Use their
	// physical names and types so standalone and stock brokers share the DML.
	statements := []string{
		`CREATE TABLE IF NOT EXISTS "message_broker_outbox" (
			"id" NUMBER(18) PRIMARY KEY, "publisher" VARCHAR2(255) NOT NULL, "message_id" VARCHAR2(255) NOT NULL,
			"body" BLOB NOT NULL, "content_type" VARCHAR2(255), "headers" VARCHAR2(4000) NOT NULL CHECK ("headers" IS JSON),
			"key" VARCHAR2(255), "correlation_id" VARCHAR2(255), "reply_to" VARCHAR2(255), "type" VARCHAR2(255),
			"timestamp" NUMBER(18) NOT NULL, "attempts" NUMBER(10) DEFAULT 0 NOT NULL,
			"next_attempt_at" NUMBER(18) NOT NULL, "last_error" CLOB, "sent_at" NUMBER(18))`,
		`CREATE INDEX IF NOT EXISTS "idx_message_broker_outbox_pending" ON "message_broker_outbox" ("sent_at", "next_attempt_at")`,
		`CREATE TABLE IF NOT EXISTS "message_broker_outbox_empty" (
			"id" NUMBER(18) PRIMARY KEY REFERENCES "message_broker_outbox" ("id") ON DELETE CASCADE,
			"fields" NUMBER(2) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS "message_broker_inbox" (
			"subscription" VARCHAR2(255) NOT NULL, "message_id" VARCHAR2(255) NOT NULL, "processed_at" NUMBER(18) NOT NULL,
			PRIMARY KEY ("subscription", "message_id"))`,
		`CREATE INDEX IF NOT EXISTS "idx_message_broker_inbox_processed" ON "message_broker_inbox" ("processed_at")`,
		`CREATE TABLE IF NOT EXISTS "message_broker_sqlite_identity" (
			"singleton" NUMBER(1) PRIMARY KEY CHECK ("singleton" = 1), "token" RAW(16) NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS "message_broker_sqlite_messages" (
			"id" NUMBER(19) GENERATED ALWAYS AS IDENTITY (ORDER) PRIMARY KEY,
			"stream" VARCHAR2(1020 BYTE) NOT NULL, "kind" NUMBER(10) NOT NULL, "body" BLOB NOT NULL, "expires_at" NUMBER(19))`,
		`CREATE INDEX IF NOT EXISTS "idx_message_broker_sqlite_stream" ON "message_broker_sqlite_messages" ("stream", "id")`,
		`CREATE INDEX IF NOT EXISTS "idx_message_broker_sqlite_expiry" ON "message_broker_sqlite_messages" ("expires_at")`,
		`CREATE TABLE IF NOT EXISTS "message_broker_sqlite_offsets" (
			"subscription" VARCHAR2(1020 BYTE) NOT NULL, "publisher" VARCHAR2(1020 BYTE) NOT NULL, "position" NUMBER(19) DEFAULT 0 NOT NULL,
			PRIMARY KEY ("subscription", "publisher"))`,
	}
	// Oracle implicitly commits DDL, so identity initialization happens later
	// in its own transaction.
	for _, statement := range statements {
		if _, err := b.db.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// Oracle stores empty VARCHAR2 values as NULL. Keep the presence of explicitly
// empty fields in a side table without changing the stock outbox columns.
func optionalFields(message *Message) [5]**string {
	return [5]**string{&message.ContentType, &message.Key, &message.CorrelationID, &message.ReplyTo, &message.Type}
}

func (b *Broker) enqueueOracle(ctx context.Context, tx *sql.Tx, publisher string, message Message, headers string, now, id int64) error {
	var singleton int
	err := tx.QueryRowContext(ctx, `SELECT "singleton" FROM "message_broker_sqlite_identity"
		WHERE "singleton" = 1 AND "token" = ? AND `+oracleDatabaseName+` = ? FOR UPDATE`, b.identity, b.databaseName).Scan(&singleton)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New(wrongDatabase)
	}
	if err != nil {
		return fmt.Errorf("identify outbox transaction database: %w", err)
	}
	if b.options.GenerateID == nil {
		if err := tx.QueryRowContext(ctx, `SELECT GREATEST(?, COALESCE(MAX("id"), 0) + 1) FROM "message_broker_outbox"`, id).Scan(&id); err != nil {
			return err
		}
	}
	var emptyFields int
	var values [5]any
	for index, field := range optionalFields(&message) {
		if *field == nil {
			continue
		}
		if **field == "" {
			emptyFields |= 1 << index
			continue
		}
		values[index] = **field
	}
	if emptyFields != 0 {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT broker_enqueue`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO "message_broker_outbox"
		("id", "publisher", "message_id", "body", "content_type", "headers", "key", "correlation_id", "reply_to", "type", "timestamp", "next_attempt_at")
		VALUES (?, ?, ?, COALESCE(?, EMPTY_BLOB()), ?, ?, ?, ?, ?, ?, ?, ?)`, id, publisher, message.MessageID,
		goora.Blob{Data: message.Body, Valid: len(message.Body) != 0}, values[0], headers, values[1], values[2], values[3], values[4],
		message.Timestamp.UnixMilli(), now); err != nil {
		return fmt.Errorf("enqueue on broker database: %w", err)
	}
	if emptyFields != 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO "message_broker_outbox_empty" ("id", "fields") VALUES (?, ?)`, id, emptyFields); err != nil {
			_, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT broker_enqueue`)
			return fmt.Errorf("enqueue on broker database: %w", errors.Join(err, rollbackErr))
		}
	}
	return nil
}

func oracleDuplicate(err error) bool {
	var oracleErr *network.OracleError
	return errors.As(err, &oracleErr) && oracleErr.ErrCode == 1
}

func (b *Broker) limitOne() string {
	if b.oracle {
		return ` FETCH FIRST 1 ROW ONLY`
	}
	return ` LIMIT 1`
}

func (b *Broker) limitBatch() string {
	if b.oracle {
		return ` FETCH FIRST ? ROWS ONLY`
	}
	return ` LIMIT ?`
}
