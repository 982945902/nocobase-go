package authentication

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func (s *Service) inspectFactorSchema() error {
	var table, verification int
	query := `SELECT (SELECT COUNT(*) FROM pragma_table_info('two_factor') WHERE "name" IN ('id','secret','backup_codes','user_id','verified','failed_verification_count','locked_until')),
		(SELECT COUNT(*) FROM pragma_table_info('verification') WHERE "name" IN ('id','identifier','value','expires_at','created_at','updated_at'))`
	if s.postgres || s.mysql {
		schema := "current_schema()"
		if s.mysql {
			schema = "DATABASE()"
		}
		query = `SELECT (SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = ` + schema + ` AND table_name = 'two_factor' AND column_name IN ('id','secret','backup_codes','user_id','verified','failed_verification_count','locked_until')),
			(SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = ` + schema + ` AND table_name = 'verification' AND column_name IN ('id','identifier','value','expires_at','created_at','updated_at'))`
	} else if s.oracle {
		query = `SELECT (SELECT COUNT(*) FROM user_tab_columns WHERE table_name = 'two_factor' AND column_name IN ('id','secret','backup_codes','user_id','verified','failed_verification_count','locked_until')),
			(SELECT COUNT(*) FROM user_tab_columns WHERE table_name = 'verification' AND column_name IN ('id','identifier','value','expires_at','created_at','updated_at')) FROM dual`
	}
	err := s.db.QueryRow(query).Scan(&table, &verification)
	s.factorSchema = err == nil && table == 7 && verification == 6
	return err
}

func (s *Service) lockFactorOwner(ctx context.Context, tx *sql.Tx, userID string) error {
	if s.mysql || s.postgres || s.oracle {
		return lockAuthOwner(ctx, tx, userID)
	}
	// Begin as a writer before reading the enrollment so a concurrent request
	// cannot change the factor between verification and session creation.
	if _, err := tx.ExecContext(ctx, `UPDATE "user" SET "two_factor_enabled" = "two_factor_enabled" WHERE FALSE`); err != nil {
		return err
	}
	var locked string
	return tx.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE u."id" = ? AND `+person, userID).Scan(&locked)
}

type factorRow struct {
	id, secret, backup string
	verified           bool
	failed             int
	lockedUntil        *timestamp
}

func (s *Service) readFactor(ctx context.Context, db authDB, userID string) (factorRow, error) {
	var row factorRow
	err := db.QueryRowContext(ctx, `SELECT "id", "secret", "backup_codes", COALESCE("verified", ?), COALESCE("failed_verification_count", 0), "locked_until" FROM "two_factor" WHERE "user_id" = ? ORDER BY "id"`+s.firstRow(), s.boolValue(true), userID).
		Scan(&row.id, &row.secret, &row.backup, &row.verified, &row.failed, &row.lockedUntil)
	return row, err
}

func (s *Service) factorUser(ctx context.Context, db authDB, id string) (user, string, error) {
	var u user
	var hash sql.NullString
	err := db.QueryRowContext(ctx, `SELECT `+userFields+`, `+s.factorEnabled+`, a."password" FROM "user" u LEFT JOIN "account" a ON `+credential+` WHERE u."id" = ?`+s.firstRow(), id).
		Scan(append(u.scanFields(), &hash)...)
	return u, hash.String, err
}

type factorVerification struct {
	value          string
	created, until timestamp
}

func (s *Service) getFactorVerification(ctx context.Context, db authDB, id string) (factorVerification, error) {
	var data factorVerification
	where, args := s.exactAuthValue(`"identifier"`, id)
	err := db.QueryRowContext(ctx, `SELECT "value", "created_at", "expires_at" FROM "verification" WHERE `+where+` ORDER BY "created_at" DESC`+s.firstRow(), args...).Scan(&data.value, &data.created, &data.until)
	if err == nil && !s.now().Before(data.until.Time) {
		return factorVerification{}, sql.ErrNoRows
	}
	return data, err
}

func (s *Service) generateFactorID() (string, error) {
	if s.options.GenerateID != nil {
		return s.options.GenerateID()
	}
	return randomDeviceCode(factorAlphabet, 32), nil
}

func (s *Service) putFactorVerification(ctx context.Context, db authDB, id, value string, until time.Time) error {
	rowID, err := s.generateFactorID()
	if err != nil {
		return err
	}
	now := s.dateValue(s.now())
	_, err = db.ExecContext(ctx, `INSERT INTO "verification" ("id", "identifier", "value", "expires_at", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?)`, rowID, id, value, s.dateValue(until), now, now)
	return err
}

func (s *Service) deleteFactorVerification(ctx context.Context, db authDB, identifier string) error {
	where, args := s.exactAuthValue(`"identifier"`, identifier)
	_, err := db.ExecContext(ctx, `DELETE FROM "verification" WHERE `+where, args...)
	return err
}

func (s *Service) consumeFactorVerification(ctx context.Context, db authDB, id, owner string) (bool, error) {
	where, args := s.exactAuthValue(`"identifier"`, id)
	result, err := db.ExecContext(ctx, `DELETE FROM "verification" WHERE `+where+` AND `+s.textEquals(`"value"`)+` AND `+s.activeExpiration(`"expires_at"`), append(args, owner, s.dateValue(s.now()))...)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Service) revokeFactorDeviceTrust(ctx context.Context, db authDB, userID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM "verification" WHERE `+s.textEquals(`"value"`)+` AND "identifier" LIKE 'trust-device-%'`, userID)
	return err
}

func (s *Service) clearFactorChallenge(ctx context.Context, db authDB, id string) error {
	for _, identifier := range []string{id, "2fa-attempts-" + id, "2fa-credential-" + id} {
		if err := s.deleteFactorVerification(ctx, db, identifier); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) currentFactorChallenge(ctx context.Context, tx *sql.Tx, id, userID string) (factorVerification, error) {
	current, err := s.getFactorVerification(ctx, tx, id)
	if err == nil && current.value != userID {
		err = sql.ErrNoRows
	}
	return current, err
}

func (s *Service) factorChallengeCredential(ctx context.Context, tx *sql.Tx, id string, challenge factorVerification, userID, hash string, username bool) (bool, error) {
	proof, err := s.getFactorVerification(ctx, tx, "2fa-credential-"+id)
	if err == nil {
		return proof.value == factorCredentialProof(s.options.Secret, id, hash, username), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	// Original Better Auth challenges only store the owner. Invalidate them if
	// the credential has changed since the password verification.
	var updated timestamp
	err = tx.QueryRowContext(ctx, `SELECT "updated_at" FROM "account" WHERE "user_id" = ? AND "account_id" = ? AND "provider_id" = 'credential' AND `+s.nonemptyPassword(`"password"`), userID, userID).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && !updated.After(challenge.created.Time), err
}
