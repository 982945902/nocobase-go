package authentication

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"
)

const deviceGrantFields = `"id", "user_code", "user_id", "expires_at", "status", "last_polled_at", "polling_interval", "client_id", "scope"`

type deviceGrant struct {
	id, userCode, status    string
	userID, clientID, scope sql.NullString
	expires, lastPolled     timestamp
	lastPolledRaw           any
	interval                sql.NullInt64
}

func (s *Service) deviceGrantByUserCode(ctx context.Context, code string) (*deviceGrant, error) {
	where, args := s.exactAuthValue(`"user_code"`, code)
	query := `SELECT ` + deviceGrantFields + ` FROM "device_code" WHERE ` + where
	grant, err := scanDeviceGrant(s.db.QueryRowContext(ctx, query, args...))
	if err != nil || grant != nil {
		return grant, err
	}
	var canonical strings.Builder
	for i := range len(code) {
		c := code[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			if strings.IndexByte(deviceUserAlphabet, c) < 0 {
				return nil, nil
			}
			canonical.WriteByte(c)
		}
	}
	if canonical.Len() == 0 || canonical.String() == code {
		return nil, nil
	}
	_, args = s.exactAuthValue(`"user_code"`, canonical.String())
	return scanDeviceGrant(s.db.QueryRowContext(ctx, query, args...))
}

func (s *Service) claimDeviceCode(ctx context.Context, grant *deviceGrant, userID string) (*deviceGrant, error) {
	query := `UPDATE "device_code" SET "user_id" = ? WHERE "id" = ? AND "user_id" IS NULL AND "status" = 'pending' AND "expires_at" >= ?`
	read := `SELECT ` + deviceGrantFields + ` FROM "device_code" WHERE "id" = ?`
	args := []any{userID, grant.id, s.dateValue(s.now())}
	if s.mysql || s.oracle {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return nil, err
		}
		claimed, err := scanDeviceGrant(tx.QueryRowContext(ctx, read+` FOR UPDATE`, grant.id))
		if err != nil {
			return nil, err
		}
		return claimed, tx.Commit()
	}
	claimed, err := scanDeviceGrant(s.db.QueryRowContext(ctx, query+` RETURNING `+deviceGrantFields, args...))
	if err != nil || claimed != nil {
		return claimed, err
	}
	return scanDeviceGrant(s.db.QueryRowContext(ctx, read, grant.id))
}

func (s *Service) redeemDeviceCode(r *http.Request, code, client string) (*session, string, *deviceFault, error) {
	ctx := r.Context()
	where, args := s.exactAuthValue(`"device_code"`, code)
	grant, err := scanDeviceGrant(s.db.QueryRowContext(ctx, `SELECT `+deviceGrantFields+` FROM "device_code" WHERE `+where, args...))
	if err != nil {
		return nil, "", nil, err
	}
	if grant == nil {
		return nil, "", &unknownDeviceCode, nil
	}
	if grant.clientID.Valid && grant.clientID.String != "" && grant.clientID.String != client {
		return nil, "", &deviceFault{400, "invalid_grant", "Client ID mismatch"}, nil
	}
	now := s.now()
	if grant.lastPolledRaw != nil && grant.interval.Valid && now.Sub(grant.lastPolled.Time) < time.Duration(grant.interval.Int64)*time.Millisecond {
		return nil, "", &deviceSlowDown, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", nil, err
	}
	defer tx.Rollback()
	current, err := s.recordDevicePoll(ctx, tx, grant, now)
	if err != nil {
		return nil, "", nil, err
	}
	if current == nil {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM "device_code" WHERE "id" = ?`, grant.id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", &unknownDeviceCode, nil
		}
		return nil, "", &deviceSlowDown, err
	}
	var fault *deviceFault
	switch {
	case current.expires.Before(s.now()):
		fault = &deviceExpired
	case current.status == "pending":
		return nil, "", &deviceFault{400, "authorization_pending", "Authorization pending"}, tx.Commit()
	case current.status == "denied":
		fault = &deviceFault{400, "access_denied", "Access denied"}
	case current.status != "approved" || !current.userID.Valid || current.userID.String == "":
		return nil, "", &deviceFault{500, "server_error", "Invalid device code status"}, tx.Commit()
	case current.clientID.String != client:
		return nil, "", &unknownDeviceCode, tx.Commit()
	}
	if fault != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM "device_code" WHERE "id" = ?`, current.id); err != nil {
			return nil, "", nil, err
		}
		return nil, "", fault, tx.Commit()
	}

	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return nil, "", nil, err
	}
	if policy.sessionUnsupported {
		return nil, "", &deviceFault{500, "server_error", "Failed to create session"}, tx.Commit()
	}
	var userID string
	err = tx.QueryRowContext(ctx, `SELECT u."id" FROM "user" u WHERE u."id" = ? AND `+person, current.userID.String).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", &deviceFault{500, "server_error", "User not found"}, tx.Commit()
	}
	if err != nil {
		return nil, "", nil, err
	}
	value, err := s.newSession(r, userID, true, policy.expiresIn)
	if err != nil {
		return nil, "", nil, err
	}
	if err := s.storeSession(ctx, tx, *value); err != nil {
		return nil, "", nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM "device_code" WHERE "id" = ?`, current.id); err != nil {
		return nil, "", nil, err
	}
	return value, current.scope.String, nil, tx.Commit()
}

func (s *Service) recordDevicePoll(ctx context.Context, tx *sql.Tx, grant *deviceGrant, now time.Time) (*deviceGrant, error) {
	if s.mysql || s.oracle {
		clientMatch, pollMatch := `"client_id" <=> ?`, `"last_polled_at" <=> ?`
		args := []any{grant.id}
		if s.oracle && !grant.clientID.Valid {
			clientMatch = `"client_id" IS NULL`
		} else {
			if s.oracle {
				clientMatch = `"client_id" = ?`
			}
			args = append(args, grant.clientID)
		}
		if s.oracle && grant.lastPolledRaw == nil {
			pollMatch = `"last_polled_at" IS NULL`
		} else {
			if s.oracle {
				pollMatch = `"last_polled_at" = ?`
			}
			args = append(args, grant.lastPolledRaw)
		}
		current, err := scanDeviceGrant(tx.QueryRowContext(ctx, `SELECT `+deviceGrantFields+` FROM "device_code"
			WHERE "id" = ? AND `+clientMatch+` AND (COALESCE("polling_interval", 0) <= 0 OR `+pollMatch+`) FOR UPDATE`, args...))
		if err != nil || current == nil {
			return current, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE "device_code" SET "last_polled_at" = ? WHERE "id" = ?`, s.dateValue(now), grant.id)
		return current, err
	}
	// SQLite reserves its writer before reading. Compare the last poll so
	// concurrent requests cannot both pass the interval check.
	return scanDeviceGrant(tx.QueryRowContext(ctx, `UPDATE "device_code" SET "last_polled_at" = ?
		WHERE "id" = ? AND "client_id" IS NOT DISTINCT FROM ?
		AND (COALESCE("polling_interval", 0) <= 0 OR "last_polled_at" IS NOT DISTINCT FROM ?)
		RETURNING `+deviceGrantFields, s.dateValue(now), grant.id, grant.clientID, grant.lastPolledRaw))
}
