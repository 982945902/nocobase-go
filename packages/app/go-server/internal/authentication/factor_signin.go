package authentication

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const factorChallengeAge = 10 * time.Minute

func factorCredentialProof(secret, id, hash string, username bool) string {
	return strconv.FormatBool(username) + ":" + base64.RawURLEncoding.EncodeToString(cookieSignature(secret, id+"!"+hash+"!"+strconv.FormatBool(username)))
}

func (s *Service) setFactorCookie(w http.ResponseWriter, kind, value string, seconds int) {
	if value != "" {
		value = signCookie(s.options.Secret, value)
	}
	http.SetCookie(w, s.cookies.cookie(s.cookies.names[kind], value, seconds))
}

func factorIdentifier(value, prefix string, size int) bool {
	suffix, ok := strings.CutPrefix(value, prefix)
	return ok && len(suffix) == size && strings.IndexFunc(suffix, func(r rune) bool { return !strings.ContainsRune(factorAlphabet+"-_", r) }) == -1
}

func (s *Service) trustProof(userID, id string) string {
	return base64.RawURLEncoding.EncodeToString(cookieSignature(s.options.Secret, userID+"!"+id))
}

func (s *Service) newFactorTrust(ctx context.Context, tx *sql.Tx, userID string, days int) (string, error) {
	id := "trust-device-" + randomDeviceCode(factorAlphabet, 32)
	err := s.putFactorVerification(ctx, tx, id, userID, s.now().Add(time.Duration(days)*24*time.Hour))
	return s.trustProof(userID, id) + "!" + id, err
}

func (s *Service) rotateFactorTrust(r *http.Request, tx *sql.Tx, userID string, days int) (string, error) {
	proof, id, ok := strings.Cut(s.signedRequestCookie(r.Header, "trust_device"), "!")
	if !ok || !factorIdentifier(id, "trust-device-", 32) || !hmac.Equal([]byte(proof), []byte(s.trustProof(userID, id))) {
		return "", nil
	}
	ctx := r.Context()
	record, err := s.getFactorVerification(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || record.value != userID {
		return "", err
	}
	consumed, err := s.consumeFactorVerification(ctx, tx, id, userID)
	if err != nil || !consumed {
		return "", err
	}
	if days == 0 {
		return "", nil
	}
	return s.newFactorTrust(ctx, tx, userID, days)
}

func (s *Service) startFactorSignIn(w http.ResponseWriter, r *http.Request, tx *sql.Tx, u user, policy loginPolicy, username, remember bool, hash string) (*session, loginPolicy, error) {
	ctx := r.Context()
	if s.factorSchema && (policy.factor.active || policy.factor.disabled) {
		row, err := s.readFactor(ctx, tx, u.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, policy, err
		}
		if err == nil && row.verified {
			if policy.factor.disabled {
				var enrolled bool
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE("two_factor_enabled", ?) FROM "user" WHERE "id" = ?`, s.boolValue(false), u.ID).Scan(&enrolled); err != nil {
					return nil, policy, err
				}
				if !enrolled {
					reject(w, http.StatusForbidden, "TWO_FACTOR_REQUIRED", "Two-factor authentication is required")
					return nil, policy, nil
				}
			}
			trust, err := s.rotateFactorTrust(r, tx, u.ID, policy.factor.trustDays)
			if err != nil {
				return nil, policy, err
			}
			if policy.factor.disabled || trust != "" {
				value, err := s.newPasswordSession(r, u.ID, remember, policy)
				if err != nil {
					return nil, policy, err
				}
				inserted, err := s.insertPasswordSession(ctx, tx, *value, u, hash, policy.requireVerified, true)
				if err != nil {
					return nil, policy, err
				}
				if !inserted {
					reject(w, http.StatusUnauthorized, "FAILED_TO_CREATE_SESSION", "Failed to create session")
					return nil, policy, nil
				}
				if err := tx.Commit(); err != nil {
					return nil, policy, err
				}
				if trust != "" {
					s.setFactorCookie(w, "trust_device", trust, policy.factor.trustDays*86400)
				} else if _, err := r.Cookie(s.cookies.names["trust_device"]); err == nil {
					s.setFactorCookie(w, "trust_device", "", -1)
				}
				return value, policy, nil
			}
			id := "2fa-" + randomDeviceCode(factorAlphabet, 20)
			until := s.now().Add(factorChallengeAge)
			for _, record := range [][2]string{{id, u.ID}, {"2fa-attempts-" + id, "0"}, {"2fa-credential-" + id, factorCredentialProof(s.options.Secret, id, hash, username)}} {
				if err := s.putFactorVerification(ctx, tx, record[0], record[1], until); err != nil {
					return nil, policy, err
				}
			}
			if err := tx.Commit(); err != nil {
				return nil, policy, err
			}
			s.clearBrowserSessionCookies(w, r)
			if remember {
				s.setFactorCookie(w, "dont_remember", "", -1)
			} else {
				s.setFactorCookie(w, "dont_remember", "true", 0)
			}
			s.setFactorCookie(w, "two_factor", id, int(factorChallengeAge.Seconds()))
			if _, err := r.Cookie(s.cookies.names["trust_device"]); err == nil {
				s.setFactorCookie(w, "trust_device", "", -1)
			}
			respond(w, http.StatusOK, map[string]any{"twoFactorRedirect": true, "twoFactorMethods": []string{"totp"}})
			return nil, policy, nil
		}
	}
	reject(w, http.StatusForbidden, "TWO_FACTOR_REQUIRED", "Two-factor authentication is required")
	return nil, policy, nil
}
