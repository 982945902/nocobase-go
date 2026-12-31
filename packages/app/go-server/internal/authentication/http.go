package authentication

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"golang.org/x/crypto/scrypt"
	"golang.org/x/text/unicode/norm"

	"nocobase.local/server/internal/apierror"
)

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.]+$`)
var emailPattern = regexp.MustCompile("^[A-Za-z0-9_'+\\-.]+@[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*\\.[A-Za-z]{2,}$")

type signInInput struct {
	Email       string  `json:"email"`
	Username    string  `json:"username"`
	Password    string  `json:"password"`
	RememberMe  *bool   `json:"rememberMe"`
	CallbackURL *string `json:"callbackURL"`
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func reject(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{code, message})
}

func readSignIn(w http.ResponseWriter, r *http.Request) (signInInput, error) {
	var input signInInput
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return input, err
	}
	switch mediaType {
	case "application/json":
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&input); err != nil {
			return input, err
		}
		if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
			return input, errors.New("invalid sign-in body")
		}
	case "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			return input, err
		}
		input.Email = r.PostForm.Get("email")
		input.Username = r.PostForm.Get("username")
		input.Password = r.PostForm.Get("password")
		if r.PostForm.Has("callbackURL") {
			value := r.PostForm.Get("callbackURL")
			input.CallbackURL = &value
		}
		if r.PostForm.Has("rememberMe") {
			value, err := strconv.ParseBool(r.PostForm.Get("rememberMe"))
			if err != nil {
				return input, err
			}
			input.RememberMe = &value
		}
	default:
		return input, errors.New("unsupported sign-in body")
	}
	return input, nil
}

func (s *Service) signIn(username bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkOrigin(w, r, true) {
			return
		}
		ctx := r.Context()
		policy, err := s.currentPolicy(ctx, s.db)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if !s.canSignIn(w, username, policy) {
			return
		}
		input, err := readSignIn(w, r)
		if err != nil {
			reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid sign-in data")
			return
		}
		login := input.Email
		invalidCode, invalidMessage := "INVALID_EMAIL_OR_PASSWORD", "Invalid email or password"
		if username {
			login = input.Username
			invalidCode, invalidMessage = "INVALID_USERNAME_OR_PASSWORD", "Invalid username or password"
			if login == "" || input.Password == "" {
				reject(w, http.StatusUnauthorized, invalidCode, invalidMessage)
				return
			}
			if !s.validateUsername(w, login) {
				return
			}
		} else if !validEmail(login) {
			reject(w, http.StatusBadRequest, "INVALID_EMAIL", "Invalid email")
			return
		}
		if !username || !s.options.UsernameCaseSensitive {
			login = strings.ToLower(login)
		}
		if passwordLength(input.Password) > policy.maxPasswordLength {
			reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
			return
		}
		if input.CallbackURL != nil && *input.CallbackURL != "" && !s.safeCallback(r, *input.CallbackURL) {
			reject(w, http.StatusForbidden, "INVALID_CALLBACK_URL", "Invalid callbackURL")
			return
		}
		u, hash, err := s.findCredentials(ctx, s.db, username, login)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		accepted, err := s.verifyPassword(ctx, hash, input.Password)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if !accepted {
			reject(w, http.StatusUnauthorized, invalidCode, invalidMessage)
			return
		}
		if u.Kind == "person" && u.DisabledAt == nil && u.DeletedAt == nil && policy.requireVerified && !u.EmailVerified && s.options.SendVerificationOnSignIn {
			s.deliverVerification(r, u, "", "", callbackValue(input.CallbackURL))
		}
		if !allowPerson(w, u, policy) {
			return
		}
		remember := input.RememberMe == nil || *input.RememberMe
		value, policy, err := s.startSession(w, r, username, remember, login, hash, &u, passwordLength(input.Password))
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if value == nil {
			return
		}
		protocolIdentity(r, u.ID, "")
		s.setSessionCookies(w, r, value.Token, remember, policy)
		redirect := input.CallbackURL != nil && *input.CallbackURL != ""
		if redirect {
			w.Header().Set("Location", *input.CallbackURL)
		}
		respond(w, http.StatusOK, struct {
			Redirect bool    `json:"redirect"`
			Token    string  `json:"token"`
			URL      *string `json:"url,omitempty"`
			User     user    `json:"user"`
		}{redirect, value.Token, input.CallbackURL, u})
	}
}

func (s *Service) canSignIn(w http.ResponseWriter, username bool, policy loginPolicy) bool {
	switch {
	case policy.unsupported || policy.sessionUnsupported:
		reject(w, http.StatusForbidden, "AUTHENTICATION_POLICY_UNSUPPORTED", "This sign-in policy is unavailable")
	case policy.passwordDisabled || username && policy.usernameDisabled:
		if username {
			reject(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "Username sign-in is unavailable")
		} else {
			reject(w, http.StatusBadRequest, "EMAIL_PASSWORD_DISABLED", "Email and password is not enabled")
		}
	default:
		return true
	}
	return false
}

func allowUser(w http.ResponseWriter, u user, policy loginPolicy) bool {
	if !allowPerson(w, u, policy) {
		return false
	}
	if u.TwoFactorEnabled {
		reject(w, http.StatusForbidden, "TWO_FACTOR_REQUIRED", "Two-factor authentication is required")
		return false
	}
	return true
}

func allowPerson(w http.ResponseWriter, u user, policy loginPolicy) bool {
	switch {
	case u.DisabledAt != nil || u.DeletedAt != nil:
		reject(w, http.StatusForbidden, "ACCOUNT_DISABLED", "This account is disabled.")
	case u.Kind != "person":
		reject(w, http.StatusForbidden, "SERVICE_ACCOUNT_NO_LOGIN", "This account cannot sign in.")
	case policy.requireVerified && !u.EmailVerified:
		reject(w, http.StatusForbidden, "EMAIL_NOT_VERIFIED", "Email not verified")
	default:
		return true
	}
	return false
}

func (s *Service) validateUsername(w http.ResponseWriter, value string) bool {
	return s.validateUsernameWithStatus(w, value, http.StatusUnprocessableEntity)
}

func (s *Service) validateUsernameWithStatus(w http.ResponseWriter, value string, status int) bool {
	switch length := passwordLength(value); {
	case length < s.options.MinUsernameLength:
		reject(w, status, "USERNAME_TOO_SHORT", "Username is too short")
	case length > s.options.MaxUsernameLength:
		reject(w, status, "USERNAME_TOO_LONG", "Username is too long")
	case !usernamePattern.MatchString(value):
		reject(w, status, "INVALID_USERNAME", "Username is invalid")
	default:
		return true
	}
	return false
}

func validEmail(email string) bool {
	return len(email) <= 320 && emailPattern.MatchString(email) && !strings.HasPrefix(email, ".") && !strings.Contains(email, "..") && !strings.Contains(email, ".@")
}

func (s *Service) hashPassword(ctx context.Context, password string) (string, error) {
	select {
	case s.passwordWork <- struct{}{}:
		defer func() { <-s.passwordWork }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return HashPassword(password)
}

func passwordLength(value string) int {
	length := 0
	for _, codepoint := range value {
		length += utf16.RuneLen(codepoint)
	}
	return length
}

func (s *Service) verifyPassword(ctx context.Context, hash, password string) (bool, error) {
	select {
	case s.passwordWork <- struct{}{}:
		defer func() { <-s.passwordWork }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	salt, expected, found := strings.Cut(hash, ":")
	digest, digestErr := hex.DecodeString(expected)
	_, saltErr := hex.DecodeString(salt)
	valid := found && len(salt) == 32 && len(digest) == 64 && saltErr == nil && digestErr == nil
	if !valid {
		salt = strings.Repeat("0", 32)
	}
	key, err := derivePassword(password, salt)
	return valid && subtle.ConstantTimeCompare(key, digest) == 1, err
}

// HashPassword produces the credential account password format used by Better Auth.
func HashPassword(password string) (string, error) {
	var saltBytes [16]byte
	rand.Read(saltBytes[:])
	salt := hex.EncodeToString(saltBytes[:])
	key, err := derivePassword(password, salt)
	if err != nil {
		return "", err
	}
	return salt + ":" + hex.EncodeToString(key), nil
}

func derivePassword(password, salt string) ([]byte, error) {
	return scrypt.Key([]byte(norm.NFKC.String(password)), []byte(salt), 16384, 16, 1, 64)
}

func (s *Service) generateID() (string, error) {
	if s.options.GenerateID != nil {
		return s.options.GenerateID()
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

func (s *Service) newSession(r *http.Request, userID string, remember bool, expiresIn time.Duration) (*session, error) {
	id, err := s.generateID()
	if err != nil {
		return nil, err
	}
	if !remember {
		expiresIn = 24 * time.Hour
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	ip, agent := s.ClientAddress(r), r.UserAgent()
	var token [20]byte
	rand.Read(token[:])
	value := base32.StdEncoding.EncodeToString(token[:])
	if demoVisitor, _ := r.Context().Value(demoVisitorKey{}).(bool); demoVisitor && s.options.EnableDemoPasswordSessions {
		value = demoVisitorSessionPrefix + value
	}
	return &session{
		ID: id, Token: value, UserID: userID,
		ExpiresAt: timestamp{now.Add(expiresIn)}, CreatedAt: timestamp{now}, UpdatedAt: timestamp{now},
		IPAddress: &ip, UserAgent: &agent,
	}, nil
}

func (s *Service) startSession(w http.ResponseWriter, r *http.Request, username, remember bool, login, hash string, u *user, passwordLength int) (*session, loginPolicy, error) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, loginPolicy{}, err
	}
	defer tx.Rollback()
	if s.factorSchema {
		if err := s.lockFactorOwner(ctx, tx, u.ID); errors.Is(err, sql.ErrNoRows) {
			reject(w, http.StatusUnauthorized, "FAILED_TO_CREATE_SESSION", "Failed to create session")
			return nil, loginPolicy{}, nil
		} else if err != nil {
			return nil, loginPolicy{}, err
		}
		current, currentHash, err := s.findCredentials(ctx, tx, username, login)
		if err != nil {
			return nil, loginPolicy{}, err
		}
		if current.ID != u.ID || currentHash != hash {
			reject(w, http.StatusUnauthorized, "FAILED_TO_CREATE_SESSION", "Failed to create session")
			return nil, loginPolicy{}, nil
		}
		*u = current
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return nil, policy, err
	}
	if !s.canSignIn(w, username, policy) || !allowPerson(w, *u, policy) {
		return nil, policy, nil
	}
	if passwordLength > policy.maxPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
		return nil, policy, nil
	}
	if u.TwoFactorEnabled {
		return s.startFactorSignIn(w, r, tx, *u, policy, username, remember, hash)
	}
	value, err := s.newPasswordSession(r, u.ID, remember, policy)
	if err != nil {
		return nil, policy, err
	}
	inserted, err := s.insertSession(ctx, tx, *value, *u, hash, policy.requireVerified)
	if err != nil {
		return nil, policy, fmt.Errorf("store browser session: %w", err)
	}
	if !inserted {
		reject(w, http.StatusUnauthorized, "FAILED_TO_CREATE_SESSION", "Failed to create session")
		return nil, policy, nil
	}
	return value, policy, tx.Commit()
}

func (s *Service) newPasswordSession(r *http.Request, userID string, remember bool, policy loginPolicy) (*session, error) {
	value, err := s.newSession(r, userID, remember, policy.expiresIn)
	if err != nil {
		return nil, err
	}
	if s.options.EnableDemoPasswordSessions {
		value.Token = demoPasswordSessionPrefix + value.Token
	}
	return value, nil
}

func (s *Service) getSession(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && !s.checkOrigin(w, r, false) {
		return
	}
	if r.Method == http.MethodPost && !s.options.DeferRefresh {
		reject(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED_DEFER_SESSION_REQUIRED", "POST method requires deferSessionRefresh to be enabled in session config")
		return
	}
	token, policy, err := s.authoritativeToken(r.Context(), r.Header)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if token == "" {
		respond(w, http.StatusOK, nil)
		return
	}
	found, err := s.findSession(r.Context(), token)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	if found == nil || !found.Session.ExpiresAt.After(now) {
		if found != nil && (!s.options.DeferRefresh || r.Method == http.MethodPost) {
			_, err = s.db.ExecContext(r.Context(), `DELETE FROM "session" WHERE "id" = ? AND "expires_at" = ?`, found.Session.ID, found.expiresRaw)
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
		}
		s.clearSessionCookies(w, r)
		respond(w, http.StatusOK, nil)
		return
	}
	disableRefresh := r.URL.Query().Get("disableRefresh") != ""
	if r.Method == http.MethodHead || disableRefresh || s.signedRequestCookie(r.Header, "dont_remember") != "" {
		respond(w, http.StatusOK, found)
		return
	}
	needsRefresh := !s.options.DisableRefresh && !found.Session.ExpiresAt.Add(policy.updateAge-policy.expiresIn).After(now)
	if s.options.DeferRefresh && r.Method == http.MethodGet {
		found.NeedsRefresh = &needsRefresh
	} else if needsRefresh {
		updated, err := s.refreshSession(r.Context(), found, now, policy.expiresIn)
		if err == nil && !updated {
			found, err = s.findSession(r.Context(), token)
		}
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if found == nil || !found.Session.ExpiresAt.After(now) {
			s.clearSessionCookies(w, r)
			reject(w, http.StatusUnauthorized, "FAILED_TO_GET_SESSION", "Failed to get session")
			return
		}
		s.setSessionCookies(w, r, token, true, policy)
	}
	respond(w, http.StatusOK, found)
}

func (s *Service) signOut(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	token, _, err := s.authoritativeToken(r.Context(), r.Header)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if token != "" {
		identity, err := s.deleteSession(r.Context(), token)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if identity != nil {
			protocolIdentity(r, identity.UserID, "")
			if s.options.OnSignOut != nil {
				s.options.OnSignOut(r.Context(), *identity)
			}
		}
	}
	s.clearSessionCookies(w, r)
	respond(w, http.StatusOK, map[string]bool{"success": true})
}

func parseOrigin(value string) (*url.URL, error) {
	origin, err := url.Parse(value)
	if err != nil || origin.User != nil || origin.Hostname() == "" || origin.Scheme != "https" && origin.Scheme != "http" {
		return nil, errors.New("invalid origin")
	}
	return origin, nil
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && originPort(a) == originPort(b)
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func requestOrigin(r *http.Request) *url.URL {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return &url.URL{Scheme: scheme, Host: r.Host}
}

func (s *Service) trustedOrigin(r *http.Request, origin *url.URL) bool {
	if s.options.PublicOrigin == "" && sameOrigin(requestOrigin(r), origin) {
		return true
	}
	for _, allowed := range s.origins {
		if sameOrigin(allowed, origin) {
			return true
		}
	}
	return false
}

func (s *Service) checkOrigin(w http.ResponseWriter, r *http.Request, signIn bool) bool {
	code, message := s.originViolation(r, signIn)
	if code != "" {
		reject(w, http.StatusForbidden, code, message)
	}
	return code == ""
}

func (s *Service) originViolation(r *http.Request, signIn bool) (string, string) {
	source := r.Header.Get("Origin")
	if source == "" {
		source = r.Header.Get("Referer")
	}
	cookies := len(r.Header.Values("Cookie")) != 0
	if !cookies && signIn && r.Header.Get("Sec-Fetch-Site") == "cross-site" && r.Header.Get("Sec-Fetch-Mode") == "navigate" {
		return "CROSS_SITE_NAVIGATION_LOGIN_BLOCKED", "Cross-site navigation login blocked"
	}
	if !cookies && (!signIn || source == "" && r.Header.Get("Sec-Fetch-Site") == "" && r.Header.Get("Sec-Fetch-Mode") == "" && r.Header.Get("Sec-Fetch-Dest") == "") {
		return "", ""
	}
	if source == "null" && r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		source = requestOrigin(r).String()
	}
	if source == "" || source == "null" {
		return "MISSING_OR_NULL_ORIGIN", "Missing or null Origin"
	}
	origin, err := parseOrigin(source)
	if err != nil || !s.trustedOrigin(r, origin) {
		return "INVALID_ORIGIN", "Invalid origin"
	}
	return "", ""
}

func (s *Service) safeCallback(r *http.Request, value string) bool {
	if strings.ContainsAny(value, "\\\r\n\t") || value != strings.TrimSpace(value) {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.IsAbs() {
		origin, err := parseOrigin(value)
		return err == nil && s.trustedOrigin(r, origin)
	}
	return parsed.Host == "" && strings.HasPrefix(parsed.Path, "/") && !strings.HasPrefix(parsed.Path, "//") && !strings.Contains(parsed.Path, "\\")
}

type attemptWindow struct {
	until time.Time
	count int
}

func (s *Service) allowAttempt(w http.ResponseWriter, r *http.Request, policy loginPolicy) bool {
	if !policy.limitEnabled {
		return true
	}
	if !s.options.explicitLimits {
		path := strings.TrimPrefix(r.URL.Path, "/api/auth")
		switch {
		case strings.HasPrefix(path, "/sign-in"), strings.HasPrefix(path, "/sign-up"), strings.HasPrefix(path, "/change-password"), strings.HasPrefix(path, "/change-email"), strings.HasPrefix(path, "/two-factor/"):
			return s.allowEndpointAttempt(w, r, 10*time.Second, 3)
		case path == "/request-password-reset", path == "/send-verification-email":
			return s.allowEndpointAttempt(w, r, time.Minute, 3)
		}
	}
	return s.allowEndpointAttempt(w, r, policy.limitWindow, policy.limitMax)
}

func (s *Service) allowEndpointAttempt(w http.ResponseWriter, r *http.Request, duration time.Duration, limit int) bool {
	if s.options.disableIPTracking {
		return true
	}
	key := s.ClientAddress(r) + " " + r.URL.Path
	if s.secondary == nil {
		duration = s.consumeAttempts([]string{key}, duration, limit, true)
		if duration == 0 {
			return true
		}
	} else {
		result, err := s.secondary.Increment(r.Context(), key, duration)
		if err != nil {
			apierror.Write(w, r, err)
			return false
		}
		if result.Count <= int64(limit) {
			return true
		}
	}
	w.Header().Set("X-Retry-After", strconv.FormatInt(int64((duration+time.Second-1)/time.Second), 10))
	respond(w, http.StatusTooManyRequests, map[string]string{"message": "Too many requests. Please try again later."})
	return false
}

func limitedAttempt(w http.ResponseWriter, ttl time.Duration, code, message string) {
	seconds := ttl / time.Second
	if ttl%time.Second > 0 {
		seconds++
	}
	w.Header().Set("Retry-After", strconv.FormatInt(max(1, int64(seconds)), 10))
	reject(w, http.StatusTooManyRequests, code, message)
}

func (s *Service) consumeAttempts(keys []string, duration time.Duration, limit int, sliding bool) time.Duration {
	now := s.now()
	s.limitMu.Lock()
	if now.Sub(s.prunedAt) >= time.Second {
		for key, previous := range s.attempts {
			if !previous.until.After(now) {
				delete(s.attempts, key)
			}
		}
		s.prunedAt = now
	}
	var retryAfter time.Duration
	for _, key := range keys {
		window := s.attempts[key]
		if !window.until.After(now) {
			window = attemptWindow{until: now.Add(duration)}
		}
		if window.count >= limit || window.count == 0 && len(s.attempts) >= 16384 {
			retryAfter = window.until.Sub(now)
			break
		}
		window.count++
		if sliding {
			window.until = now.Add(duration)
		}
		s.attempts[key] = window
	}
	s.limitMu.Unlock()
	return retryAfter
}

// Both *sql.DB and *sql.Tx read the effective live authentication policy.
type policyQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}
