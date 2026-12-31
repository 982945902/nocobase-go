package authentication

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"nocobase.local/server/internal/apierror"
)

type factorInput struct {
	Password       string
	Issuer         string
	Method         string
	Code           *string
	TrustDevice    bool
	DisableSession bool
}

func (s *Service) registerTwoFactor(mux *http.ServeMux) {
	for _, action := range []string{"enable", "disable", "get-totp-uri", "generate-backup-codes", "verify-totp", "verify-backup-code", "send-otp", "verify-otp"} {
		s.registerAuthRoute(mux, "POST /api/auth/two-factor/"+action, func(w http.ResponseWriter, r *http.Request) {
			policy, err := s.currentPolicy(r.Context(), s.db)
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			if !policy.factor.active {
				http.NotFound(w, r)
				return
			}
			if !s.checkOrigin(w, r, false) {
				return
			}
			var input factorInput
			if !readAuthJSON(w, r, &input) {
				return
			}
			switch action {
			case "send-otp", "verify-otp":
				reject(w, http.StatusBadRequest, "OTP_NOT_CONFIGURED", "otp isn't configured")
			case "verify-totp", "verify-backup-code":
				if input.Code == nil {
					reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
					return
				}
				err = s.verifyFactor(w, r, action == "verify-backup-code", input)
			default:
				err = s.manageFactor(w, r, action, input)
			}
			if err != nil {
				apierror.Write(w, r, err)
			}
		})
	}
}

func (s *Service) manageFactor(w http.ResponseWriter, r *http.Request, action string, input factorInput) error {
	found := s.sensitiveSession(w, r)
	if found == nil {
		return nil
	}
	if action == "enable" && input.Method != "" && input.Method != "totp" && input.Method != "otp" {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
		return nil
	}
	ctx := r.Context()
	u, hash, err := s.factorUser(ctx, s.db, found.User.ID)
	if err != nil {
		return err
	}
	valid, err := s.verifyPassword(ctx, hash, input.Password)
	if err != nil {
		return err
	}
	if input.Password == "" || !valid {
		reject(w, http.StatusBadRequest, "INVALID_PASSWORD", "Invalid password")
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ok, err := s.lockFactorSession(ctx, tx, found)
	if err != nil {
		return err
	}
	if !ok {
		reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
		return nil
	}
	u, currentHash, err := s.factorUser(ctx, tx, u.ID)
	if err != nil {
		return err
	}
	if currentHash != hash {
		reject(w, http.StatusBadRequest, "INVALID_PASSWORD", "Invalid password")
		return nil
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !policy.factor.active {
		http.NotFound(w, r)
		return nil
	}
	if policy.sessionUnsupported {
		reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
		return nil
	}
	row, err := s.readFactor(ctx, tx, u.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	issuer := input.Issuer
	if issuer == "" {
		issuer = policy.factor.issuer
	}
	ring := s.factorKeyring()
	var body any
	var replacement *session
	switch action {
	case "enable":
		if input.Method == "otp" {
			reject(w, http.StatusBadRequest, "OTP_NOT_CONFIGURED", "otp isn't configured")
			return nil
		}
		if row.verified {
			reject(w, http.StatusBadRequest, "TOTP_ALREADY_ENABLED", "TOTP is already enabled")
			return nil
		}
		raw := []byte(randomDeviceCode(factorAlphabet, 32))
		codes, backup := ring.newBackupCodes()
		if row.id == "" {
			id, idErr := s.generateFactorID()
			if idErr != nil {
				return idErr
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO "two_factor" ("id", "user_id", "secret", "backup_codes", "verified", "failed_verification_count") VALUES (?, ?, ?, ?, ?, 0)`, id, u.ID, ring.encrypt(raw), backup, s.boolValue(false))
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE "two_factor" SET "secret" = ?, "backup_codes" = ? WHERE "id" = ?`, ring.encrypt(raw), backup, row.id)
		}
		body = map[string]any{"method": "totp", "totpURI": factorURI(issuer, u.Email, factorBase32.EncodeToString(raw)), "backupCodes": codes}
	case "disable":
		_, err = tx.ExecContext(ctx, `UPDATE "user" SET "two_factor_enabled" = ?, "updated_at" = ? WHERE "id" = ?`, s.boolValue(false), s.dateValue(s.now()), u.ID)
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM "two_factor" WHERE "user_id" = ?`, u.ID)
		}
		if err == nil {
			err = s.revokeFactorDeviceTrust(ctx, tx, u.ID)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `DELETE FROM "verification" WHERE `+s.textEquals(`"value"`)+` AND "identifier" LIKE '2fa-%'`, u.ID)
		}
		if err == nil {
			replacement, err = s.replaceFactorSession(r, tx, found, policy)
		}
		body = map[string]bool{"status": true}
	case "get-totp-uri":
		if row.id == "" {
			reject(w, http.StatusBadRequest, "TOTP_NOT_ENABLED", "TOTP isn't enabled")
			return nil
		}
		key, err := ring.totpKey(row.secret)
		if err != nil {
			return err
		}
		body = map[string]string{"totpURI": factorURI(policy.factor.issuer, u.Email, key)}
	case "generate-backup-codes":
		if !u.TwoFactorEnabled || !row.verified {
			reject(w, http.StatusBadRequest, "TWO_FACTOR_NOT_ENABLED", "Two factor isn't enabled")
			return nil
		}
		codes, backup := ring.newBackupCodes()
		_, err = tx.ExecContext(ctx, `UPDATE "two_factor" SET "backup_codes" = ? WHERE "id" = ?`, backup, row.id)
		body = map[string]any{"status": true, "backupCodes": codes}
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if replacement != nil {
		s.finishFactorReplacement(w, r, found, replacement, policy)
		s.setFactorCookie(w, "trust_device", "", -1)
		s.setFactorCookie(w, "two_factor", "", -1)
	}
	respond(w, http.StatusOK, body)
	return nil
}

func (s *Service) lockFactorSession(ctx context.Context, tx *sql.Tx, found *sessionResult) (bool, error) {
	if found.cached {
		return s.checkCachedSession(ctx, tx, found)
	}
	if err := s.lockFactorOwner(ctx, tx, found.User.ID); err != nil {
		return false, ignoreMissingFactor(err)
	}
	where, args := s.exactAuthValue(`"token"`, found.Session.Token)
	query := `SELECT "id" FROM "session" WHERE ` + where + ` AND "id" = ? AND "user_id" = ? AND ` + s.activeExpiration(`"expires_at"`)
	if s.mysql || s.postgres || s.oracle {
		query += ` FOR UPDATE`
	}
	var locked string
	err := tx.QueryRowContext(ctx, query, append(args, found.Session.ID, found.User.ID, s.dateValue(s.now()))...).Scan(&locked)
	return err == nil, ignoreMissingFactor(err)
}

func ignoreMissingFactor(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (s *Service) replaceFactorSession(r *http.Request, tx *sql.Tx, found *sessionResult, policy loginPolicy) (*session, error) {
	value, err := s.newPasswordSession(r, found.User.ID, true, policy)
	if err != nil {
		return nil, err
	}
	if err := s.storeSession(r.Context(), tx, *value); err != nil {
		return nil, err
	}
	if s.sharedSessions() {
		_, err = s.revokeShared(r.Context(), tx, found.User.ID, "single", found.Session.Token)
		return value, err
	}
	_, err = tx.ExecContext(r.Context(), `DELETE FROM "session" WHERE "id" = ? AND "user_id" = ?`, found.Session.ID, found.User.ID)
	return value, err
}

func (s *Service) finishFactorReplacement(w http.ResponseWriter, r *http.Request, found *sessionResult, value *session, policy loginPolicy) {
	s.setSessionCookies(w, r, value.Token, true, policy)
	if s.options.OnSignOut != nil {
		disconnectSessions(r.Context(), s.options.OnSignOut, []Identity{{SessionID: found.Session.ID, UserID: found.User.ID}})
	}
}
