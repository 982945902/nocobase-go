package authentication

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func invalidFactorChallenge(w http.ResponseWriter) {
	reject(w, http.StatusUnauthorized, "INVALID_TWO_FACTOR_COOKIE", "Invalid two factor cookie")
}

func (s *Service) verifyFactor(w http.ResponseWriter, r *http.Request, backup bool, input factorInput) error {
	ctx := r.Context()
	found, err := s.activeSession(r)
	if err != nil {
		return err
	}
	id := s.signedRequestCookie(r.Header, "two_factor")
	var owner string
	if found != nil {
		owner = found.User.ID
	} else {
		if !factorIdentifier(id, "2fa-", 20) {
			invalidFactorChallenge(w)
			return nil
		}
		record, err := s.getFactorVerification(ctx, s.db, id)
		if errors.Is(err, sql.ErrNoRows) {
			invalidFactorChallenge(w)
			return nil
		}
		if err != nil {
			return err
		}
		owner = record.value
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if found != nil {
		ok, err := s.lockFactorSession(ctx, tx, found)
		if err != nil {
			return err
		}
		if !ok {
			reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
			return nil
		}
	} else if err := s.lockFactorOwner(ctx, tx, owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			invalidFactorChallenge(w)
			return nil
		}
		return err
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
	u, hash, err := s.factorUser(ctx, tx, owner)
	if err != nil {
		return err
	}
	var challenge factorVerification
	var attempts int
	if found == nil {
		challenge, err = s.currentFactorChallenge(ctx, tx, id, owner)
		if errors.Is(err, sql.ErrNoRows) {
			invalidFactorChallenge(w)
			return nil
		}
		if err != nil {
			return err
		}
		proof, err := s.getFactorVerification(ctx, tx, "2fa-credential-"+id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		username := strings.HasPrefix(proof.value, "true:")
		if !s.canSignIn(w, username, policy) || !allowPerson(w, u, policy) {
			return nil
		}
		valid, err := s.factorChallengeCredential(ctx, tx, id, challenge, owner, hash, username)
		if err != nil {
			return err
		}
		if !valid || hash == "" {
			invalidFactorChallenge(w)
			return nil
		}
		record, err := s.getFactorVerification(ctx, tx, "2fa-attempts-"+id)
		if errors.Is(err, sql.ErrNoRows) {
			invalidFactorChallenge(w)
			return nil
		}
		if err != nil {
			return err
		}
		attempts, err = strconv.Atoi(record.value)
		if err != nil || attempts < 0 || attempts >= 5 {
			if err := s.clearFactorChallenge(ctx, tx, id); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			s.setFactorCookie(w, "two_factor", "", -1)
			reject(w, http.StatusBadRequest, "TOO_MANY_ATTEMPTS_REQUEST_NEW_CODE", "Too many attempts. Please request a new code.")
			return nil
		}
	}
	row, err := s.readFactor(ctx, tx, owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !row.verified && (found == nil || backup) {
		code, message := "TOTP_NOT_ENABLED", "TOTP isn't enabled"
		if backup {
			code, message = "BACKUP_CODES_NOT_ENABLED", "Backup codes aren't enabled"
		}
		reject(w, http.StatusBadRequest, code, message)
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	if row.lockedUntil != nil && found == nil {
		if row.lockedUntil.After(now) {
			reject(w, http.StatusTooManyRequests, "ACCOUNT_TEMPORARILY_LOCKED", "Account temporarily locked")
			return nil
		}
		row.failed = 0
	}
	ring := s.factorKeyring()
	valid := false
	var updatedBackup string
	if backup {
		plaintext, err := ring.decrypt(row.backup)
		if err != nil {
			return err
		}
		var codes []string
		if err := json.Unmarshal(plaintext, &codes); err != nil {
			return err
		}
		for i, code := range codes {
			if subtle.ConstantTimeCompare([]byte(code), []byte(*input.Code)) == 1 {
				updatedBackup = ring.encryptBackupCodes(append(codes[:i], codes[i+1:]...))
				valid = true
				break
			}
		}
	} else {
		key, err := ring.totpKey(row.secret)
		if err != nil {
			return err
		}
		valid = validateFactorTOTP(key, *input.Code, now)
	}
	if !valid {
		if found == nil {
			attemptsID := "2fa-attempts-" + id
			if err := s.deleteFactorVerification(ctx, tx, attemptsID); err != nil {
				return err
			}
			if err := s.putFactorVerification(ctx, tx, attemptsID, strconv.Itoa(attempts+1), challenge.until.Time); err != nil {
				return err
			}
			row.failed++
			var until any
			if row.failed >= 10 {
				until = s.dateValue(now.Add(15 * time.Minute))
			}
			if _, err := tx.ExecContext(ctx, `UPDATE "two_factor" SET "failed_verification_count" = ?, "locked_until" = ? WHERE "id" = ?`, row.failed, until, row.id); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		if backup {
			reject(w, http.StatusUnauthorized, "INVALID_BACKUP_CODE", "Invalid backup code")
		} else {
			reject(w, http.StatusUnauthorized, "INVALID_CODE", "Invalid code")
		}
		return nil
	}
	if backup {
		// Compare-and-swap also guards consumption by the original Better Auth server.
		where, args := s.exactAuthValue(`"backup_codes"`, row.backup)
		if s.oracle {
			where = s.textEquals(`"backup_codes"`)
		}
		result, err := tx.ExecContext(ctx, `UPDATE "two_factor" SET "backup_codes" = ? WHERE "id" = ? AND `+where, append([]any{updatedBackup, row.id}, args...)...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			reject(w, http.StatusConflict, "CONFLICT", "Failed to verify backup code. Please try again.")
			return nil
		}
	}
	var value *session
	var trust string
	remember := s.signedRequestCookie(r.Header, "dont_remember") == ""
	if found == nil {
		consumed, err := s.consumeFactorVerification(ctx, tx, id, owner)
		if err != nil {
			return err
		}
		if !consumed {
			invalidFactorChallenge(w)
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "two_factor" SET "failed_verification_count" = 0, "locked_until" = NULL WHERE "id" = ?`, row.id); err != nil {
			return err
		}
		if err := s.clearFactorChallenge(ctx, tx, id); err != nil {
			return err
		}
		if !backup || !input.DisableSession {
			value, err = s.newPasswordSession(r, owner, remember, policy)
			if err != nil {
				return err
			}
			inserted, err := s.insertPasswordSession(ctx, tx, *value, u, hash, policy.requireVerified, true)
			if err != nil {
				return err
			}
			if !inserted {
				reject(w, http.StatusUnauthorized, "FAILED_TO_CREATE_SESSION", "Failed to create session")
				return nil
			}
			if input.TrustDevice && policy.factor.trustDays != 0 {
				trust, err = s.newFactorTrust(ctx, tx, owner, policy.factor.trustDays)
				if err != nil {
					return err
				}
			}
		}
	} else if !row.verified {
		if _, err := tx.ExecContext(ctx, `UPDATE "two_factor" SET "verified" = ? WHERE "id" = ?`, s.boolValue(true), row.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE "user" SET "two_factor_enabled" = ?, "updated_at" = ? WHERE "id" = ?`, s.boolValue(true), s.dateValue(now), owner); err != nil {
			return err
		}
		u.TwoFactorEnabled = true
		u.UpdatedAt = timestamp{now}
		value, err = s.replaceFactorSession(r, tx, found, policy)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	protocolIdentity(r, u.ID, "")
	body := map[string]any{"user": u}
	if found == nil {
		s.setFactorCookie(w, "two_factor", "", -1)
	}
	if trust != "" {
		s.setFactorCookie(w, "trust_device", trust, policy.factor.trustDays*86400)
	}
	switch {
	case found != nil && value != nil:
		s.finishFactorReplacement(w, r, found, value, policy)
		body["token"] = value.Token
	case value != nil:
		s.setSessionCookies(w, r, value.Token, remember, policy)
		body["token"] = value.Token
	case found != nil:
		body["token"] = found.Session.Token
	}
	respond(w, http.StatusOK, body)
	return nil
}
