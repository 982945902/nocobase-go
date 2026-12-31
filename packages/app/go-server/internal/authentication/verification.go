package authentication

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nocobase.local/server/internal/apierror"
)

// AccountEmail is the recipient and link handed to the configured mail provider.
// Token grants the requested operation and must be handled as a credential.
type AccountEmail struct {
	UserID, Name, Email, NewEmail, URL, Token string
}

const (
	changeEmailConfirmation = "change-email-confirmation"
	changeEmailVerification = "change-email-verification"
)

func (s *Service) authLink(endpoint string, query url.Values) string {
	base := *s.origins[0] // A mail provider is available only with an explicit public origin.
	base.Path = strings.TrimRight(s.options.BasePath, "/") + "/api/auth" + endpoint
	base.RawPath, base.RawQuery, base.Fragment = "", query.Encode(), ""
	return base.String()
}

func appendQuery(target *url.URL, key, value string) string {
	query := target.Query()
	query.Set(key, value)
	target.RawQuery = query.Encode()
	return target.String()
}

func authRedirect(w http.ResponseWriter, target string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

func (s *Service) reportMailFailure(ctx context.Context, category string) {
	if s.options.OnMailFailure != nil {
		s.options.OnMailFailure(ctx, category)
	}
}

type verificationClaims struct {
	Email       string `json:"email"`
	UserID      string `json:"userId,omitempty"`
	UpdateTo    string `json:"updateTo,omitempty"`
	RequestType string `json:"requestType,omitempty"`
	IssuedAt    int64  `json:"iat"`
	ExpiresAt   int64  `json:"exp"`
	NotBefore   int64  `json:"nbf,omitempty"`
}

var jwtEncoding = base64.RawURLEncoding.Strict()

func (s *Service) verificationToken(u user, updateTo, requestType string) string {
	now := s.now()
	claims, _ := json.Marshal(verificationClaims{
		Email: strings.ToLower(u.Email), UserID: u.ID, UpdateTo: updateTo, RequestType: requestType,
		IssuedAt: now.Unix(), ExpiresAt: now.Add(s.options.EmailVerificationExpiresIn).Unix(),
	})
	const hs256Header = "eyJhbGciOiJIUzI1NiJ9"
	value := hs256Header + "." + jwtEncoding.EncodeToString(claims)
	return value + "." + jwtEncoding.EncodeToString(cookieSignature(s.options.Secret, value))
}

func (s *Service) parseVerification(token string) (verificationClaims, string) {
	var claims verificationClaims
	if len(token) > 8192 || strings.ContainsAny(token, "\r\n") {
		return claims, "INVALID_TOKEN"
	}
	value, encodedSignature, ok := strings.Cut(token, ".")
	if !ok {
		return claims, "INVALID_TOKEN"
	}
	encodedClaims, signature, ok := strings.Cut(encodedSignature, ".")
	if !ok {
		return claims, "INVALID_TOKEN"
	}
	mac, err := jwtEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(mac, cookieSignature(s.options.Secret, token[:len(token)-len(signature)-1])) {
		return claims, "INVALID_TOKEN"
	}
	var header struct {
		Alg  string   `json:"alg"`
		Crit []string `json:"crit"`
	}
	decoded, err := jwtEncoding.DecodeString(value)
	if err != nil || json.Unmarshal(decoded, &header) != nil || header.Alg != "HS256" || len(header.Crit) != 0 {
		return claims, "INVALID_TOKEN"
	}
	decoded, err = jwtEncoding.DecodeString(encodedClaims)
	now := s.now().Unix()
	if err != nil || json.Unmarshal(decoded, &claims) != nil || claims.ExpiresAt == 0 || claims.NotBefore > now || !validEmail(claims.Email) {
		return claims, "INVALID_TOKEN"
	}
	if claims.ExpiresAt <= now {
		return claims, "TOKEN_EXPIRED"
	}
	return claims, ""
}

func (s *Service) verificationAvailable(ctx context.Context) bool {
	return s.options.SendEmailVerification != nil && s.options.PublicOrigin != "" && s.mailAvailable(ctx)
}

func (s *Service) deliverVerification(r *http.Request, u user, updateTo, requestType, callback string) {
	if !s.verificationAvailable(r.Context()) {
		return
	}
	if callback == "" {
		callback = "/"
	}
	token := s.verificationToken(u, updateTo, requestType)
	email, send := u.Email, s.options.SendEmailVerification
	if requestType == changeEmailConfirmation {
		send = s.options.SendChangeEmailConfirmation
	} else if updateTo != "" {
		email = updateTo
	}
	if send == nil || strings.HasSuffix(email, ".invalid") {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if send(ctx, AccountEmail{UserID: u.ID, Name: u.Name, Email: email, NewEmail: updateTo, Token: token,
		URL: s.authLink("/verify-email", url.Values{"token": {token}, "callbackURL": {callback}})}) != nil {
		s.reportMailFailure(ctx, "email-verification")
	}
}

func (s *Service) activeUserByEmail(ctx context.Context, email string) (*user, error) {
	var u user
	err := s.db.QueryRowContext(ctx, `SELECT `+userFields+`, `+s.factorEnabled+` FROM "user" u WHERE u."email" = ? AND `+person,
		email).Scan(u.scanFields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

func (s *Service) sendVerification(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	if !s.verificationAvailable(r.Context()) {
		reject(w, http.StatusBadRequest, "VERIFICATION_EMAIL_NOT_ENABLED", "Verification email isn't enabled")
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
	var input struct{ Email, CallbackURL string }
	if !readAuthJSON(w, r, &input) || !s.authLinkCallback(w, r, input.CallbackURL, "callbackURL") {
		return
	}
	if !validEmail(input.Email) {
		reject(w, http.StatusBadRequest, "INVALID_EMAIL", "Invalid email")
		return
	}
	found, err := s.activeSession(r)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	email := strings.ToLower(input.Email)
	if found != nil {
		if !strings.EqualFold(found.User.Email, email) {
			reject(w, http.StatusBadRequest, "EMAIL_MISMATCH", "Email mismatch")
			return
		}
		if found.User.EmailVerified {
			reject(w, http.StatusBadRequest, "EMAIL_ALREADY_VERIFIED", "Email already verified")
			return
		}
		s.deliverVerification(r, found.User, "", "", input.CallbackURL)
	} else {
		started := time.Now()
		u, err := s.activeUserByEmail(ctx, email)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if u != nil && !u.EmailVerified {
			s.deliverVerification(r, *u, "", "", input.CallbackURL)
		}
		timer := time.NewTimer(time.Until(started.Add(500 * time.Millisecond)))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return
		}
	}
	respond(w, http.StatusOK, map[string]bool{"status": true})
}

func verificationError(w http.ResponseWriter, callback, code string) {
	if callback != "" {
		target, _ := url.Parse(callback)
		authRedirect(w, appendQuery(target, "error", code))
		return
	}
	messages := map[string]string{"INVALID_TOKEN": "Invalid token", "TOKEN_EXPIRED": "Token expired", "USER_NOT_FOUND": "User not found", "INVALID_USER": "Invalid user"}
	reject(w, http.StatusUnauthorized, code, messages[code])
}

func (s *Service) verifyEmail(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	callback := query.Get("callbackURL")
	if !s.authLinkCallback(w, r, callback, "callbackURL") {
		return
	}
	if !query.Has("token") {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "token is required")
		return
	}
	claims, failure := s.parseVerification(query.Get("token"))
	if failure != "" {
		verificationError(w, callback, failure)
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
	u, err := s.activeUserByEmail(ctx, claims.Email)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if u == nil {
		verificationError(w, callback, "USER_NOT_FOUND")
		return
	}
	if claims.UserID != "" && claims.UserID != u.ID {
		verificationError(w, callback, "INVALID_TOKEN")
		return
	}
	if claims.UpdateTo != "" {
		if err := s.verifyEmailChange(w, r, *u, claims, callback); err != nil {
			apierror.Write(w, r, err)
		}
		return
	}
	if !u.EmailVerified {
		if err := s.markEmailVerified(w, r, policy, *u, callback); err != nil {
			apierror.Write(w, r, err)
		}
		return
	}
	verifiedResponse(w, callback, nil)
}

func verifiedResponse(w http.ResponseWriter, callback string, u *user) {
	if callback != "" {
		authRedirect(w, callback)
		return
	}
	respond(w, http.StatusOK, struct {
		Status bool  `json:"status"`
		User   *user `json:"user"`
	}{true, u})
}

func (s *Service) markEmailVerified(w http.ResponseWriter, r *http.Request, policy loginPolicy, u user, callback string) error {
	ctx := r.Context()
	var found *sessionResult
	var err error
	if s.options.SignInAfterVerification {
		found, err = s.activeSession(r)
		if err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	factor, err := s.updateEmailVerified(ctx, tx, u)
	if errors.Is(err, sql.ErrNoRows) {
		verificationError(w, callback, "INVALID_TOKEN")
		return nil
	}
	if err != nil {
		return err
	}
	var issued *session
	if s.options.SignInAfterVerification && !policy.passwordDisabled && !factor && (found == nil || found.User.ID != u.ID) {
		issued, err = s.newSession(r, u.ID, true, policy.expiresIn)
		if err != nil {
			return err
		}
		if err := s.storeSession(ctx, tx, *issued); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if issued != nil {
		s.setSessionCookies(w, r, issued.Token, true, policy)
	}
	verifiedResponse(w, callback, nil)
	return nil
}

func (s *Service) updateEmailVerified(ctx context.Context, tx *sql.Tx, u user) (bool, error) {
	query := `UPDATE "user" AS u SET "email_verified" = TRUE, "updated_at" = ?
		WHERE "id" = ? AND "email" = ? AND ` + person + ` AND NOT "email_verified"`
	args := []any{s.dateValue(s.now()), u.ID, u.Email}
	if s.oracle {
		query = `UPDATE "user" u SET "email_verified" = 1, "updated_at" = ?
			WHERE "id" = ? AND "email" = ? AND ` + person + ` AND "email_verified" = 0`
	}
	var factor bool
	if s.mysql || s.oracle {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if count == 0 {
			return false, sql.ErrNoRows
		}
		err = tx.QueryRowContext(ctx, `SELECT `+s.factorEnabled+` FROM "user" u WHERE "id" = ?`, u.ID).Scan(&factor)
		return factor, err
	}
	returningFactor := s.factorEnabled
	if !s.postgres {
		// SQLite resolves the base table name in RETURNING.
		returningFactor = strings.ReplaceAll(returningFactor, "u.", `"user".`)
	}
	err := tx.QueryRowContext(ctx, query+` RETURNING `+returningFactor, args...).Scan(&factor)
	return factor, err
}

func (s *Service) changeEmail(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	found := s.sensitiveSession(w, r)
	if found == nil {
		return
	}
	if !s.options.ChangeEmailEnabled {
		reject(w, http.StatusBadRequest, "CHANGE_EMAIL_DISABLED", "Change email is disabled")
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
	var input struct{ NewEmail, CallbackURL string }
	if !readAuthJSON(w, r, &input) || !s.authLinkCallback(w, r, input.CallbackURL, "callbackURL") {
		return
	}
	if !validEmail(input.NewEmail) {
		reject(w, http.StatusBadRequest, "INVALID_EMAIL", "Invalid email")
		return
	}
	newEmail, u := strings.ToLower(input.NewEmail), found.User
	if strings.EqualFold(u.Email, newEmail) {
		reject(w, http.StatusBadRequest, "EMAIL_IS_THE_SAME", "Email is the same")
		return
	}
	immediate := !u.EmailVerified && s.options.UpdateUnverifiedEmail
	if !immediate && !s.verificationAvailable(r.Context()) {
		reject(w, http.StatusBadRequest, "VERIFICATION_EMAIL_NOT_ENABLED", "Verification email isn't enabled")
		return
	}
	var taken bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE "email" = ?)`, newEmail).Scan(&taken); err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !taken {
		requestType := changeEmailVerification
		if immediate {
			updated, err := s.saveEmailChange(ctx, u, newEmail, found, false)
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			if updated {
				u.Email = newEmail
				s.deliverVerification(r, u, "", "", input.CallbackURL)
			}
		} else {
			if u.EmailVerified && s.options.SendChangeEmailConfirmation != nil {
				requestType = changeEmailConfirmation
			}
			s.deliverVerification(r, u, newEmail, requestType, input.CallbackURL)
		}
	}
	respond(w, http.StatusOK, map[string]bool{"status": true})
}

func (s *Service) verifyEmailChange(w http.ResponseWriter, r *http.Request, u user, claims verificationClaims, callback string) error {
	if !s.options.ChangeEmailEnabled || claims.UserID != u.ID || !validEmail(claims.UpdateTo) || claims.UpdateTo != strings.ToLower(claims.UpdateTo) || claims.UpdateTo == u.Email {
		verificationError(w, callback, "INVALID_TOKEN")
		return nil
	}
	found, err := s.activeSession(r)
	if err != nil {
		return err
	}
	if found != nil && found.User.ID != u.ID {
		verificationError(w, callback, "INVALID_USER")
		return nil
	}
	switch claims.RequestType {
	case changeEmailConfirmation:
		if !s.verificationAvailable(r.Context()) {
			verificationError(w, callback, "INVALID_TOKEN")
			return nil
		}
		s.deliverVerification(r, u, claims.UpdateTo, changeEmailVerification, callback)
		verifiedResponse(w, callback, nil)
	case changeEmailVerification, "":
		verified := claims.RequestType == changeEmailVerification && u.EmailVerified
		changed, err := s.saveEmailChange(r.Context(), u, claims.UpdateTo, nil, verified)
		if err != nil {
			return err
		}
		if !changed {
			verificationError(w, callback, "INVALID_TOKEN")
			return nil
		}
		u.Email, u.EmailVerified, u.UpdatedAt = claims.UpdateTo, verified, timestamp{s.now()}
		if claims.RequestType == "" {
			s.deliverVerification(r, u, "", "", callback)
		}
		verifiedResponse(w, callback, &u)
	default:
		verificationError(w, callback, "INVALID_TOKEN")
	}
	return nil
}

func (s *Service) saveEmailChange(ctx context.Context, u user, email string, found *sessionResult, verified bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	alias := " AS u"
	if s.oracle {
		alias = " u"
	}
	query := `UPDATE "user"` + alias + ` SET "email" = ?, "email_verified" = ?, "updated_at" = ?
		WHERE "id" = ? AND "email" = ? AND "email_verified" = ? AND ` + person
	args := []any{email, s.boolValue(verified), s.dateValue(s.now()), u.ID, u.Email, s.boolValue(u.EmailVerified)}
	if !s.mysql {
		query += ` AND NOT EXISTS (SELECT 1 FROM "user" WHERE "email" = ?)`
		args = append(args, email)
	}
	if found != nil {
		if !found.Session.ExpiresAt.After(s.now()) {
			return false, nil
		}
		if found.cached {
			if found.User.ID != u.ID {
				return false, nil
			}
			valid, err := s.checkCachedSession(ctx, tx, found)
			if err != nil || !valid {
				return false, err
			}
		} else {
			query += ` AND EXISTS (SELECT 1 FROM "session" WHERE "user_id" = u."id" AND "id" = ? AND "token" = ? AND "expires_at" = ?)`
			args = append(args, found.Session.ID, found.Session.Token, found.expiresRaw)
		}
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		if s.duplicateWrite(err) {
			return false, nil
		}
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	if err := s.revokeResetLinks(ctx, tx, u.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
