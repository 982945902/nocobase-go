package authentication

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
)

type signUpInput struct {
	Name, Email, Password                         *string
	Username, DisplayUsername, Image, CallbackURL *string
	RememberMe                                    *bool
}

type userSessionResponse struct {
	Token *string `json:"token"`
	User  user    `json:"user"`
}

func decodeAuthJSON(r *http.Request, value any) error {
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("unexpected auth request body")
	}
	return nil
}

func readAuthJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if err := decodeAuthJSON(r, value); err != nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
		return false
	}
	return true
}

func decodeSignUp(w http.ResponseWriter, r *http.Request, input *signUpInput) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "application/x-www-form-urlencoded" && r.ParseForm() == nil {
		for name, field := range map[string]**string{
			"name": &input.Name, "email": &input.Email, "password": &input.Password,
			"username": &input.Username, "displayUsername": &input.DisplayUsername,
			"image": &input.Image, "callbackURL": &input.CallbackURL,
		} {
			if r.PostForm.Has(name) {
				value := r.PostForm.Get(name)
				*field = &value
			}
		}
		if !r.PostForm.Has("rememberMe") {
			return true
		}
		if remember, err := strconv.ParseBool(r.PostForm.Get("rememberMe")); err == nil {
			input.RememberMe = &remember
			return true
		}
	} else if mediaType == "application/json" && decodeAuthJSON(r, input) == nil {
		return true
	}
	reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid sign-up data")
	return false
}

func (s *Service) authLinkCallback(w http.ResponseWriter, r *http.Request, value, field string) bool {
	if value != "" && !s.safeCallback(r, value) {
		if field == "redirectTo" {
			reject(w, http.StatusForbidden, "INVALID_REDIRECT_URL", "Invalid redirectURL")
		} else {
			reject(w, http.StatusForbidden, "INVALID_CALLBACK_URL", "Invalid callbackURL")
		}
		return false
	}
	return true
}

func callbackValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func checkPasswordLength(w http.ResponseWriter, password string, policy loginPolicy) bool {
	length := passwordLength(password)
	if length < policy.minPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_SHORT", "Password too short")
		return false
	}
	if length > policy.maxPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
		return false
	}
	return true
}

func signUpAllowed(w http.ResponseWriter, policy loginPolicy) bool {
	if policy.passwordDisabled || policy.signUpDisabled {
		reject(w, http.StatusBadRequest, "EMAIL_PASSWORD_SIGN_UP_DISABLED", "Email and password sign up is not enabled")
		return false
	}
	return allowAuthMutation(w, policy)
}

func allowAuthMutation(w http.ResponseWriter, policy loginPolicy) bool {
	if policy.unsupported || policy.sessionUnsupported {
		reject(w, http.StatusForbidden, "AUTHENTICATION_POLICY_UNSUPPORTED", "This authentication policy is unavailable")
		return false
	}
	return true
}

func (s *Service) signUp(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, true) {
		return
	}
	ctx := r.Context()
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !signUpAllowed(w, policy) {
		return
	}
	var input signUpInput
	if !decodeSignUp(w, r, &input) {
		return
	}
	if input.Name == nil || input.Password == nil || *input.Password == "" {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid sign-up data")
		return
	}
	if input.Email == nil || !validEmail(*input.Email) {
		reject(w, http.StatusBadRequest, "INVALID_EMAIL", "Invalid email")
		return
	}
	callback := callbackValue(input.CallbackURL)
	if !checkPasswordLength(w, *input.Password, policy) || !s.authLinkCallback(w, r, callback, "callbackURL") {
		return
	}
	if policy.usernameDisabled {
		if input.Username != nil {
			reject(w, http.StatusBadRequest, "FIELD_NOT_ALLOWED", "username is not allowed to be set")
			return
		}
	} else if input.Username == nil && input.DisplayUsername != nil {
		value := *input.DisplayUsername
		if usernamePattern.MatchString(value) && len(value) >= s.options.MinUsernameLength && len(value) <= s.options.MaxUsernameLength {
			input.Username = &value
		}
	}
	if input.Username != nil {
		if !s.validateUsernameWithStatus(w, *input.Username, http.StatusBadRequest) {
			return
		}
		value := s.normalizeUsername(*input.Username)
		input.Username = &value
	}
	hash, err := s.hashPassword(ctx, *input.Password)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	id, err := s.generateID()
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	now := timestamp{s.now().UTC()}
	u := user{ID: id, Name: *input.Name, Email: strings.ToLower(*input.Email), Image: input.Image, Username: input.Username, Kind: "person", CreatedAt: now, UpdatedAt: now}
	if err := s.registerUser(w, r, u, input, hash); err != nil {
		apierror.Write(w, r, err)
	}
}

func (s *Service) registerUser(w http.ResponseWriter, r *http.Request, u user, input signUpInput, hash string) error {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.dateValue(u.CreatedAt.Time)
	query := `INSERT INTO "user" ("id", "name", "email", "email_verified", "image", "username", "kind", "created_at", "updated_at")
		VALUES (?, ?, ?, ?, ?, ?, 'person', ?, ?)`
	if !s.mysql && !s.oracle {
		query += ` ON CONFLICT DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, query, u.ID, u.Name, u.Email, s.boolValue(false), u.Image, u.Username, now, now)
	var count int64
	if err == nil {
		count, err = result.RowsAffected()
	} else if s.duplicateWrite(err) {
		err = nil
	}
	if err != nil {
		return err
	}
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !signUpAllowed(w, policy) || !checkPasswordLength(w, *input.Password, policy) {
		return nil
	}
	if policy.usernameDisabled && u.Username != nil {
		reject(w, http.StatusBadRequest, "FIELD_NOT_ALLOWED", "username is not allowed to be set")
		return nil
	}
	skipSession := policy.signUpWithoutSession || policy.requireVerified
	if count == 0 {
		var emailTaken, usernameTaken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE "email" = ?), EXISTS(SELECT 1 FROM "user" WHERE "username" = ?)`, u.Email, u.Username).Scan(&emailTaken, &usernameTaken); err != nil {
			return err
		}
		switch {
		case usernameTaken:
			reject(w, http.StatusBadRequest, "USERNAME_IS_ALREADY_TAKEN", "Username is already taken. Please try another.")
		case emailTaken && skipSession:
			respond(w, http.StatusOK, userSessionResponse{User: u})
		case emailTaken:
			reject(w, http.StatusUnprocessableEntity, "USER_ALREADY_EXISTS_USE_ANOTHER_EMAIL", "User already exists. Use another email.")
		default:
			reject(w, http.StatusUnprocessableEntity, "FAILED_TO_CREATE_USER", "Failed to create user")
		}
		return nil
	}
	accountID, err := s.generateID()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO "account" ("id", "account_id", "provider_id", "user_id", "password", "created_at", "updated_at")
		VALUES (?, ?, 'credential', ?, ?, ?, ?)`, accountID, u.ID, u.ID, hash, now, now); err != nil {
		return err
	}
	if err := s.options.Authorization.InitializePerson(ctx, tx, u.ID, now); err != nil {
		return err
	}
	remember := input.RememberMe == nil || *input.RememberMe
	var value *session
	if !skipSession {
		value, err = s.newSession(r, u.ID, remember, policy.expiresIn)
		if err != nil {
			return err
		}
		inserted, err := s.insertSession(ctx, tx, *value, u, hash, false)
		if err != nil {
			return err
		}
		if !inserted {
			reject(w, http.StatusBadRequest, "FAILED_TO_CREATE_SESSION", "Failed to create session")
			return nil
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	protocolIdentity(r, u.ID, "")
	response := userSessionResponse{User: u}
	if value != nil {
		s.setSessionCookies(w, r, value.Token, remember, policy)
		response.Token = &value.Token
	}
	send := s.options.SendVerificationOnSignUp
	if send != nil && *send || send == nil && policy.requireVerified {
		s.deliverVerification(r, u, "", "", callbackValue(input.CallbackURL))
	}
	respond(w, http.StatusOK, response)
	return nil
}

func (s *Service) normalizeUsername(username string) string {
	if !s.options.UsernameCaseSensitive {
		return strings.ToLower(username)
	}
	return username
}

func (s *Service) usernameAvailable(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	ctx := r.Context()
	policy, err := s.currentPolicy(ctx, s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if policy.passwordDisabled || policy.usernameDisabled {
		reject(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "Username sign-in is unavailable")
		return
	}
	if !allowAuthMutation(w, policy) {
		return
	}
	if policy.signUpDisabled {
		identity, err := s.Identity(ctx, r.Header)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if identity == nil {
			reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Sign in to check whether a username is available.")
			return
		}
	}
	var input struct{ Username *string }
	if !readAuthJSON(w, r, &input) {
		return
	}
	if input.Username == nil || *input.Username == "" {
		reject(w, http.StatusUnprocessableEntity, "INVALID_USERNAME", "Username is invalid")
		return
	}
	if !s.validateUsername(w, *input.Username) {
		return
	}
	var taken bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE "username" = ?)`, s.normalizeUsername(*input.Username)).Scan(&taken); err != nil {
		apierror.Write(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]bool{"available": !taken})
}

func (s *Service) activeSession(r *http.Request) (*sessionResult, error) {
	token, _, err := s.authoritativeToken(r.Context(), r.Header)
	if err != nil || token == "" {
		return nil, err
	}
	found, err := s.findSession(r.Context(), token)
	if err != nil || found == nil || !found.Session.ExpiresAt.After(s.now()) {
		return nil, err
	}
	protocolIdentity(r, found.User.ID, "")
	return found, nil
}

func (s *Service) sensitiveSession(w http.ResponseWriter, r *http.Request) *sessionResult {
	found, err := s.activeSession(r)
	if err != nil {
		apierror.Write(w, r, err)
		return nil
	}
	if found == nil {
		reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
	}
	return found
}

func disconnectSessions(ctx context.Context, hook func(context.Context, Identity), revoked []Identity) {
	ctx = context.WithoutCancel(ctx)
	for _, identity := range revoked {
		hook(ctx, identity)
	}
}
