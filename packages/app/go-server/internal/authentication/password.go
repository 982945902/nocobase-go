package authentication

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
)

const resetTokenPrefix = "reset-password:"
const resetResponse = "If this email exists in our system, check your email for the reset link"

func (s *Service) resetAvailable(policy loginPolicy) bool {
	return !policy.resetDisabled && !policy.passwordDisabled && !policy.unsupported && !policy.sessionUnsupported && s.options.SendPasswordReset != nil && s.options.PublicOrigin != ""
}

func (s *Service) mailAvailable(ctx context.Context) bool {
	if s.options.MailSenderAvailable == nil {
		return true
	}
	available, err := s.options.MailSenderAvailable(ctx)
	return err == nil && available
}

func (s *Service) resetPolicy(w http.ResponseWriter, r *http.Request) (loginPolicy, bool) {
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return policy, false
	}
	if !s.resetAvailable(policy) || !s.mailAvailable(r.Context()) {
		reject(w, http.StatusBadRequest, "RESET_PASSWORD_DISABLED", "Password reset is disabled.")
		return policy, false
	}
	return policy, true
}

func (s *Service) requestPasswordReset(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	if _, ok := s.resetPolicy(w, r); !ok {
		return
	}
	var input struct{ Email, RedirectTo string }
	if !readAuthJSON(w, r, &input) || !s.authLinkCallback(w, r, input.RedirectTo, "redirectTo") {
		return
	}
	if !validEmail(input.Email) {
		reject(w, http.StatusBadRequest, "INVALID_EMAIL", "Invalid email")
		return
	}
	email := strings.ToLower(input.Email)
	if !s.allowPasswordReset(w, r, email) {
		return
	}
	if err := s.issueReset(w, r, email, input.RedirectTo); err != nil {
		apierror.Write(w, r, err)
	}
}

func (s *Service) allowPasswordReset(w http.ResponseWriter, r *http.Request, email string) bool {
	const code, message = "PASSWORD_RESET_RATE_LIMIT", "Please try again later."
	address := s.ClientAddress(r)
	if s.resetCounter == nil {
		if ttl := s.consumeAttempts([]string{"reset address " + address, "reset email " + email}, time.Minute, 3, false); ttl > 0 {
			limitedAttempt(w, ttl, code, message)
			return false
		}
		return true
	}
	if address == "" {
		address = "no-trusted-ip"
	}
	for _, key := range []string{address, "email:" + email} {
		hash := sha256.Sum256([]byte(key))
		result, err := s.resetCounter.Increment(r.Context(), hex.EncodeToString(hash[:]), 1, time.Minute)
		if err != nil {
			apierror.Write(w, r, err)
			return false
		}
		if result.Count > 3 {
			limitedAttempt(w, result.TTL, code, message)
			return false
		}
	}
	return true
}

func (s *Service) issueReset(w http.ResponseWriter, r *http.Request, email, redirect string) error {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UTC()
	if _, err := tx.ExecContext(ctx, `DELETE FROM "verification" WHERE "expires_at" < ? AND "identifier" LIKE 'reset-password:%'`, s.dateValue(now)); err != nil {
		return err
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !s.resetAvailable(policy) {
		reject(w, http.StatusBadRequest, "RESET_PASSWORD_DISABLED", "Password reset is disabled.")
		return nil
	}
	var random [18]byte
	rand.Read(random[:])
	token := base64.RawURLEncoding.EncodeToString(random[:])
	var id string
	verificationID, err := s.generateID()
	if err != nil {
		return err
	}
	query := `INSERT INTO "verification" ("id", "identifier", "value", "expires_at", "created_at", "updated_at")
		SELECT ?, ?, u."id", ?, ?, ? FROM "user" u JOIN "account" a ON ` + credential + `
		WHERE u."email" = ? AND ` + person + ` AND ` + s.nonemptyPassword(`a."password"`) + ` AND lower(u."email") NOT LIKE '%.invalid'`
	args := []any{verificationID, resetTokenPrefix + token, s.dateValue(now.Add(policy.resetExpires)), s.dateValue(now), s.dateValue(now), email}
	if s.mysql || s.oracle {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 0 {
			if err := tx.QueryRowContext(ctx, `SELECT "value" FROM "verification" WHERE "id" = ?`, verificationID).Scan(&id); err != nil {
				return err
			}
		}
	} else {
		err = tx.QueryRowContext(ctx, query+` RETURNING "value"`, args...).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if id != "" {
		link := s.authLink("/reset-password/"+token, url.Values{"callbackURL": {redirect}})
		s.queueResetMail(r, AccountEmail{UserID: id, Email: email, URL: link, Token: token})
	}
	respond(w, http.StatusOK, struct {
		Status  bool   `json:"status"`
		Message string `json:"message"`
	}{true, resetResponse})
	return nil
}

func (s *Service) queueResetMail(r *http.Request, delivery AccountEmail) {
	ctx := context.WithoutCancel(r.Context())
	select {
	case s.resetMailWork <- struct{}{}:
		go func() {
			defer func() { <-s.resetMailWork }()
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			value, err := s.readReset(ctx, s.db, delivery.Token, false)
			if err != nil {
				s.reportMailFailure(ctx, "password-reset")
				return
			}
			if value != nil && value.email == delivery.Email {
				delivery.Name = value.name
				if s.options.SendPasswordReset(ctx, delivery) != nil {
					s.reportMailFailure(ctx, "password-reset")
				}
			}
		}()
	default:
		s.reportMailFailure(ctx, "password-reset-capacity")
	}
}

type authDB interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type resetValue struct {
	userID, accountID, email, name string
	issued, expires                timestamp
}

func (s *Service) readReset(ctx context.Context, db authDB, token string, consume bool) (*resetValue, error) {
	var reset resetValue
	where, args := s.exactAuthValue(`"identifier"`, resetTokenPrefix+token)
	query := `SELECT "value", "created_at", "expires_at" FROM "verification" WHERE ` + where + ` ORDER BY "created_at" DESC, "id" DESC` + s.firstRow()
	var err error
	if consume && (s.mysql || s.oracle) {
		var id string
		locked := `SELECT "id", "value", "created_at", "expires_at" FROM "verification" WHERE ` + where + ` ORDER BY "created_at" DESC, "id" DESC LIMIT 1 FOR UPDATE`
		if s.oracle {
			locked = `SELECT "id", "value", "created_at", "expires_at" FROM "verification" WHERE "id" = (SELECT "id" FROM "verification" WHERE ` + where + ` ORDER BY "created_at" DESC, "id" DESC FETCH FIRST 1 ROW ONLY) FOR UPDATE`
		}
		err = db.QueryRowContext(ctx, locked, args...).
			Scan(&id, &reset.userID, &reset.issued, &reset.expires)
		if err == nil {
			_, err = db.ExecContext(ctx, `DELETE FROM "verification" WHERE "id" = ?`, id)
		}
	} else {
		if consume {
			query = `DELETE FROM "verification" WHERE "id" = (SELECT "id" FROM "verification" WHERE "identifier" = ? ORDER BY "created_at" DESC, "id" DESC LIMIT 1)
				RETURNING "value", "created_at", "expires_at"`
		}
		err = db.QueryRowContext(ctx, query, args...).Scan(&reset.userID, &reset.issued, &reset.expires)
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && !reset.expires.After(s.now()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var updated, disabled *timestamp
	err = db.QueryRowContext(ctx, `SELECT a."id", a."updated_at", u."last_disabled_at", u."email", u."name" FROM "user" u JOIN "account" a ON `+credential+`
		WHERE u."id" = ? AND `+person+` AND `+s.nonemptyPassword(`a."password"`), reset.userID).Scan(&reset.accountID, &updated, &disabled, &reset.email, &reset.name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (updated != nil && reset.issued.Before(updated.Time) || disabled != nil && reset.issued.Before(disabled.Time)) {
		return nil, nil
	}
	return &reset, err
}

func (s *Service) resetPasswordCallback(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.resetPolicy(w, r); !ok {
		return
	}
	query := r.URL.Query()
	if !query.Has("callbackURL") {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "callbackURL is required")
		return
	}
	callback, token := query.Get("callbackURL"), r.PathValue("token")
	if !s.authLinkCallback(w, r, callback, "callbackURL") {
		return
	}
	if callback == "" {
		authRedirect(w, s.authLink("/error", url.Values{"error": {"INVALID_TOKEN"}}))
		return
	}
	value, err := s.readReset(r.Context(), s.db, token, false)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	resolved, _ := url.Parse(s.options.PublicOrigin)
	target, _ := url.Parse(callback)
	target = resolved.ResolveReference(target)
	if value == nil {
		authRedirect(w, appendQuery(target, "error", "INVALID_TOKEN"))
		return
	}
	authRedirect(w, appendQuery(target, "token", token))
}

func (s *Service) resetPassword(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	policy, ok := s.resetPolicy(w, r)
	if !ok {
		return
	}
	var input struct {
		Token       string
		NewPassword *string
	}
	if !readAuthJSON(w, r, &input) {
		return
	}
	if input.Token == "" {
		input.Token = r.URL.Query().Get("token")
	}
	if input.Token == "" {
		invalidReset(w)
		return
	}
	if input.NewPassword == nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "newPassword is required")
		return
	}
	if !checkPasswordLength(w, *input.NewPassword, policy) {
		return
	}
	ctx := r.Context()
	value, err := s.readReset(ctx, s.db, input.Token, false)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if value == nil {
		invalidReset(w)
		return
	}
	hash, err := s.hashPassword(ctx, *input.NewPassword)
	if err == nil {
		err = s.applyReset(w, r, input.Token, *input.NewPassword, hash, value.userID)
	}
	if err != nil {
		apierror.Write(w, r, err)
	}
}

func invalidReset(w http.ResponseWriter) {
	reject(w, http.StatusBadRequest, "INVALID_TOKEN", "Invalid token.")
}

func (s *Service) applyReset(w http.ResponseWriter, r *http.Request, token, password, hash, ownerID string) error {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.mysql || s.oracle || s.postgres && s.factorSchema {
		if err := lockAuthOwner(ctx, tx, ownerID); errors.Is(err, sql.ErrNoRows) {
			invalidReset(w)
			return nil
		} else if err != nil {
			return err
		}
	}
	value, err := s.readReset(ctx, tx, token, true)
	if err != nil {
		return err
	}
	if value == nil || value.userID != ownerID {
		invalidReset(w)
		return nil
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !s.resetAvailable(policy) {
		reject(w, http.StatusBadRequest, "RESET_PASSWORD_DISABLED", "Password reset is disabled.")
		return nil
	}
	if !checkPasswordLength(w, password, policy) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "account" SET "password" = ?, "updated_at" = ? WHERE "id" = ?`, hash, s.dateValue(s.now()), value.accountID); err != nil {
		return err
	}
	if err := s.revokeResetLinks(ctx, tx, value.userID); err != nil {
		return err
	}
	var revoked []Identity
	if !policy.preserveResetSessions {
		revoked, err = s.revokeUserSessions(ctx, tx, value.userID)
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	protocolIdentity(r, value.userID, "")
	disconnectSessions(ctx, s.options.OnSignOut, revoked)
	respond(w, http.StatusOK, map[string]bool{"status": true})
	return nil
}

func (s *Service) revokeResetLinks(ctx context.Context, tx *sql.Tx, userID string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM "verification" WHERE `+s.textEquals(`"value"`)+` AND "identifier" LIKE 'reset-password:%'`, userID)
	return err
}

func (s *Service) revokeUserSessions(ctx context.Context, tx *sql.Tx, userID string) ([]Identity, error) {
	if s.sharedSessions() {
		return s.revokeShared(ctx, tx, userID, "all", "")
	}
	if s.options.OnSignOut == nil {
		_, err := tx.ExecContext(ctx, `DELETE FROM "session" WHERE "user_id" = ?`, userID)
		return nil, err
	}
	if s.mysql || s.oracle {
		return deleteLockedSessions(ctx, tx, `"user_id" = ?`, userID)
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM "session" WHERE "user_id" = ? RETURNING "id"`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revoked []Identity
	for rows.Next() {
		identity := Identity{UserID: userID}
		if err := rows.Scan(&identity.SessionID); err != nil {
			return nil, err
		}
		revoked = append(revoked, identity)
	}
	return revoked, rows.Err()
}

func (s *Service) changePassword(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	found := s.sensitiveSession(w, r)
	if found == nil {
		return
	}
	ctx := r.Context()
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !allowAuthMutation(w, policy) {
		return
	}
	var input struct {
		NewPassword, CurrentPassword *string
		RevokeOtherSessions          bool
	}
	if !readAuthJSON(w, r, &input) {
		return
	}
	if input.NewPassword == nil || input.CurrentPassword == nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Current and new passwords are required")
		return
	}
	if !checkPasswordLength(w, *input.NewPassword, policy) {
		return
	}
	if passwordLength(*input.CurrentPassword) > policy.maxPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
		return
	}
	u := found.User
	var hash sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT "password" FROM "account" WHERE "user_id" = ? AND "account_id" = ? AND "provider_id" = 'credential'`, u.ID, u.ID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) || err == nil && hash.String == "" {
		reject(w, http.StatusBadRequest, "CREDENTIAL_ACCOUNT_NOT_FOUND", "Credential account not found")
		return
	}
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	valid, err := s.verifyPassword(ctx, hash.String, *input.CurrentPassword)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !valid {
		reject(w, http.StatusBadRequest, "INVALID_PASSWORD", "Invalid password")
		return
	}
	nextHash, err := s.hashPassword(ctx, *input.NewPassword)
	if err == nil {
		err = s.applyPasswordChange(w, r, found, hash.String, nextHash, *input.NewPassword, passwordLength(*input.CurrentPassword), input.RevokeOtherSessions)
	}
	if err != nil {
		apierror.Write(w, r, err)
	}
}

func (s *Service) applyPasswordChange(w http.ResponseWriter, r *http.Request, found *sessionResult, oldHash, newHash, password string, currentLength int, revoke bool) error {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, session := found.User, found.Session
	if s.mysql || s.oracle || s.postgres && s.factorSchema {
		if err := lockAuthOwner(ctx, tx, u.ID); errors.Is(err, sql.ErrNoRows) {
			reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
			return nil
		} else if err != nil {
			return err
		}
	}
	query := `UPDATE "account" SET "password" = ?, "updated_at" = ?
		WHERE "user_id" = ? AND "account_id" = ? AND "provider_id" = 'credential' AND ` + s.textEquals(`"password"`)
	args := []any{newHash, s.dateValue(s.now()), u.ID, u.ID, oldHash}
	if found.cached {
		valid, err := s.checkCachedSession(ctx, tx, found)
		if err != nil {
			return err
		}
		if !valid {
			reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
			return nil
		}
	} else {
		query += ` AND EXISTS (SELECT 1 FROM "session" ss JOIN "user" u ON u."id" = ss."user_id"
			WHERE ss."id" = ? AND ss."token" = ? AND u."id" = "account"."user_id" AND ` + person + `)`
		args = append(args, session.ID, session.Token)
	}
	change, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	count, err := change.RowsAffected()
	if err != nil {
		return err
	}
	expires := session.ExpiresAt
	if !found.cached {
		err = tx.QueryRowContext(ctx, `SELECT "expires_at" FROM "session" WHERE "id" = ? AND "token" = ?`, session.ID, session.Token).Scan(&expires)
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && !expires.After(s.now()) {
		reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
		return nil
	}
	if err != nil {
		return err
	}
	if count != 1 {
		reject(w, http.StatusBadRequest, "INVALID_PASSWORD", "Invalid password")
		return nil
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !allowAuthMutation(w, policy) || !checkPasswordLength(w, password, policy) {
		return nil
	}
	if currentLength > policy.maxPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
		return nil
	}
	if err := s.revokeResetLinks(ctx, tx, u.ID); err != nil {
		return err
	}
	response := userSessionResponse{User: u}
	var revoked []Identity
	remember := s.signedRequestCookie(r.Header, "dont_remember") == ""
	if revoke {
		revoked, err = s.revokeUserSessions(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		value, err := s.newSession(r, u.ID, remember, policy.expiresIn)
		if err != nil {
			return err
		}
		if err := s.storeSession(ctx, tx, *value); err != nil {
			return err
		}
		response.Token = &value.Token
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	disconnectSessions(ctx, s.options.OnSignOut, revoked)
	if response.Token != nil {
		s.setSessionCookies(w, r, *response.Token, remember, policy)
	}
	respond(w, http.StatusOK, response)
	return nil
}
