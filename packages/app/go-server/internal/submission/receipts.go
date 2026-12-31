// Package submission stores operation receipts in the business transaction.
package submission

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/sijms/go-ora/v2/network"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const retryWindow = 24 * time.Hour

var keyPattern = regexp.MustCompile(`(?i)^([0-9]{13})\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func refusal(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: apierror.AppDomain, Message: message})
}

func expiry(key string, now time.Time) (time.Time, error) {
	if key == "" {
		return time.Time{}, refusal(apierror.InvalidArgument, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
	}
	match := keyPattern.FindStringSubmatch(key)
	if match == nil {
		return time.Time{}, refusal(apierror.FailedPrecondition, "INVALID_OPERATION_KEY", "An operation key must contain a millisecond timestamp and UUID.")
	}
	millis, _ := strconv.ParseInt(match[1], 10, 64)
	issued := time.UnixMilli(millis)
	if issued.After(now.Add(time.Minute)) {
		return time.Time{}, refusal(apierror.FailedPrecondition, "OPERATION_CLOCK_SKEW", "The operation key is in the future.")
	}
	until := issued.Add(retryWindow)
	if !until.After(now) {
		return time.Time{}, refusal(apierror.FailedPrecondition, "OPERATION_EXPIRED", "The operation retry window has expired. Check its outcome before starting another operation.")
	}
	return until, nil
}

// Execute records a successful operation or replays its saved response. Callers
// authorize the action first, and recheck target access in authorizeReplay.
func Execute[T any](ctx context.Context, db *sql.DB, key, principal, operation string, input any, authorizeReplay func(T) error, execute func(*sql.Tx) (T, error)) (data T, replayed bool, err error) {
	tx, id, result, err := Begin(ctx, db, key, principal, operation, input)
	if err != nil {
		return data, false, err
	}
	if tx == nil {
		if err := json.Unmarshal(result, &data); err != nil {
			return data, false, err
		}
		if authorizeReplay != nil {
			if err := authorizeReplay(data); err != nil {
				return data, false, err
			}
		}
		return data, true, nil
	}
	defer tx.Rollback()
	data, err = execute(tx)
	if err != nil {
		return data, false, err
	}
	return data, false, Complete(ctx, tx, id, data)
}

// Begin claims a receipt for a caller that owns the business transaction until Complete or rollback.
func Begin(ctx context.Context, db *sql.DB, key, principal, operation string, input any) (*sql.Tx, string, json.RawMessage, error) {
	until, err := expiry(key, time.Now())
	if err != nil {
		return nil, "", nil, err
	}
	id, err := Digest([]string{principal, operation, key})
	if err != nil {
		return nil, "", nil, err
	}
	fingerprint, err := Digest(input)
	if err != nil {
		return nil, "", nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", nil, err
	}
	held, receipt, err := claimReceipt(ctx, tx, db, id, fingerprint, until)
	if err != nil {
		tx.Rollback()
		return nil, "", nil, err
	}
	if receipt.Valid {
		if err := tx.Rollback(); err != nil {
			return nil, "", nil, err
		}
		if held != fingerprint {
			return nil, "", nil, refusal(apierror.AlreadyExists, "OPERATION_CONFLICT", "This operation key belongs to a different request.")
		}
		result := bytes.TrimSpace([]byte(receipt.String))
		// Node stores the serialized response as a JSON string. Earlier Go
		// versions stored response objects directly in the same JSON column.
		if len(result) != 0 && result[0] == '"' {
			var text string
			if err := json.Unmarshal(result, &text); err != nil {
				return nil, "", nil, err
			}
			result = []byte(text)
		}
		return nil, "", result, nil
	}
	return tx, id, nil, nil
}

// Complete stores the result in the same transaction as the protected operation.
func Complete(ctx context.Context, tx *sql.Tx, id string, data any) error {
	result, err := json.Marshal(data)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(string(result))
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "mutation_receipts" SET "result" = ? WHERE "id" = ?`, string(encoded), id); err != nil {
		return err
	}
	return tx.Commit()
}

func claimReceipt(ctx context.Context, tx *sql.Tx, db *sql.DB, id, fingerprint string, until time.Time) (string, sql.NullString, error) {
	var held string
	var receipt sql.NullString
	query := `INSERT INTO "mutation_receipts" ("id", "digest", "result", "expires_at") VALUES (?, ?, NULL, ?)`
	if database.IsOracle(db) {
		// A competing insert waits on the unique key. If it fails, the winner's
		// transaction has committed the complete receipt before we read it.
		_, err := tx.ExecContext(ctx, query, id, fingerprint, date(db, until))
		var duplicate *network.OracleError
		if !errors.As(err, &duplicate) || duplicate.ErrCode != 1 {
			return held, receipt, err
		}
		err = tx.QueryRowContext(ctx, `SELECT "digest", "result" FROM "mutation_receipts" WHERE "id" = ?`, id).Scan(&held, &receipt)
		return held, receipt, err
	}
	mySQL := database.IsMySQL(db)
	if mySQL {
		// An exclusive duplicate-key lock serializes waiters even when the
		// first claimant rolls back. A completed receipt always has a result.
		query += ` ON DUPLICATE KEY UPDATE "id" = "id"`
	} else {
		query += ` ON CONFLICT("id") DO NOTHING`
	}
	claim, err := tx.ExecContext(ctx, query, id, fingerprint, date(db, until))
	if err != nil {
		return held, receipt, err
	}
	if !mySQL {
		count, err := claim.RowsAffected()
		if err != nil || count != 0 {
			return held, receipt, err
		}
		var result string
		err = tx.QueryRowContext(ctx, `SELECT digest, result FROM mutation_receipts WHERE id = ?`, id).Scan(&held, &result)
		return held, sql.NullString{String: result, Valid: err == nil}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT digest, result FROM mutation_receipts WHERE id = ?`, id).Scan(&held, &receipt)
	return held, receipt, err
}

func date(db *sql.DB, t time.Time) any {
	if database.IsMySQL(db) || database.IsOracle(db) {
		return t.UTC().Truncate(time.Millisecond)
	}
	t = t.Local().Truncate(time.Millisecond)
	if database.IsPostgres(db) {
		return t
	}
	return t.Format("2006-01-02T15:04:05.000")
}

// Prune deletes up to limit expired receipts for a scheduled cleanup job.
func Prune(ctx context.Context, db *sql.DB, limit int) (int64, error) {
	if limit < 1 || limit > 5000 {
		return 0, errors.New("receipt cleanup limit must be between 1 and 5000")
	}
	query := `DELETE FROM mutation_receipts WHERE id IN
		(SELECT id FROM mutation_receipts WHERE expires_at <= ? LIMIT ?)`
	if database.IsMySQL(db) {
		query = `DELETE FROM mutation_receipts WHERE expires_at <= ? ORDER BY expires_at, id LIMIT ?`
	} else if database.IsOracle(db) {
		query = `DELETE FROM "mutation_receipts" WHERE "id" IN
			(SELECT "id" FROM "mutation_receipts" WHERE "expires_at" <= ? ORDER BY "expires_at", "id" FETCH FIRST ? ROWS ONLY)`
	}
	rows, err := db.ExecContext(ctx, query, date(db, time.Now()), limit)
	if err != nil {
		return 0, err
	}
	return rows.RowsAffected()
}
