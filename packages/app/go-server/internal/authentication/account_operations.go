package authentication

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
)

type accountSummary struct {
	ID         string    `json:"id"`
	AccountID  string    `json:"accountId"`
	ProviderID string    `json:"providerId"`
	UserID     string    `json:"userId"`
	CreatedAt  timestamp `json:"createdAt"`
	UpdatedAt  timestamp `json:"updatedAt"`
	Scopes     []string  `json:"scopes"`
}

func (s *Service) listAccounts(w http.ResponseWriter, r *http.Request) {
	found := s.sensitiveSession(w, r)
	if found == nil {
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT "id", "account_id", "provider_id", "user_id", "created_at", "updated_at", "scope"
		FROM "account" WHERE "user_id" = ?`, found.User.ID)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	defer rows.Close()
	values := []accountSummary{}
	for rows.Next() {
		var account accountSummary
		var scope sql.NullString
		if err := rows.Scan(&account.ID, &account.AccountID, &account.ProviderID, &account.UserID,
			&account.CreatedAt, &account.UpdatedAt, &scope); err != nil {
			apierror.Write(w, r, err)
			return
		}
		account.Scopes = []string{}
		for part := range strings.SplitSeq(scope.String, ",") {
			if part = strings.TrimSpace(part); part != "" {
				account.Scopes = append(account.Scopes, part)
			}
		}
		values = append(values, account)
	}
	if err := rows.Err(); err != nil {
		apierror.Write(w, r, err)
		return
	}
	respond(w, http.StatusOK, values)
}

func (s *Service) unlinkAccount(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	var input struct{ AccountID *string }
	if !readAuthJSON(w, r, &input) {
		return
	}
	if input.AccountID == nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
		return
	}
	found := s.freshSession(w, r)
	if found == nil {
		return
	}
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	var enabledProviders []string
	if policy.passwordDisabled {
		enabledProviders = []string{}
		if s.options.SignInProviders != nil {
			entries, err := s.options.SignInProviders(r.Context(), "")
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			for _, entry := range entries {
				if id, ok := entry["provider"].(string); ok && id != "" {
					enabledProviders = append(enabledProviders, id)
				}
			}
		}
	}
	removed, lastAccount, err := s.deleteLinkedAccount(r.Context(), found.User.ID, *input.AccountID, enabledProviders)
	switch {
	case err != nil:
		apierror.Write(w, r, err)
	case lastAccount:
		reject(w, http.StatusBadRequest, "FAILED_TO_UNLINK_LAST_ACCOUNT", "You can't unlink your last account")
	case !removed:
		reject(w, http.StatusBadRequest, "ACCOUNT_NOT_FOUND", "Account not found")
	default:
		authOperationOK(w)
	}
}

func (s *Service) deleteLinkedAccount(ctx context.Context, userID, accountID string, enabledProviders []string) (removed, lastAccount bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	if s.postgres || s.mysql || s.oracle {
		// Serialize unlinks for this owner before evaluating the last-account rule.
		if err := lockAuthOwner(ctx, tx, userID); err != nil {
			return false, false, err
		}
	}
	// On SQLite this first write takes the writer lock before reading the count.
	allowUnlink := `?`
	if s.oracle {
		allowUnlink = `? = 1`
	}
	where := ` FROM "account" WHERE "id" = ? AND "user_id" = ?
		AND EXISTS (SELECT 1 FROM "user" u WHERE u."id" = "account"."user_id" AND ` + person + `)
		AND (` + allowUnlink + ` OR (SELECT COUNT(*) FROM "account" WHERE "user_id" = ?) > 1)`
	args := []any{accountID, userID, s.boolValue(s.options.AllowUnlinkingAll), userID}
	if enabledProviders != nil {
		if len(enabledProviders) == 0 {
			where += ` AND 1 = 0`
		} else {
			where += ` AND EXISTS (SELECT 1 FROM "account" other WHERE other."user_id" = ? AND other."id" <> ?
				AND other."provider_id" IN (?` + strings.Repeat(", ?", len(enabledProviders)-1) + `))`
			args = append(args, userID, accountID)
			for _, provider := range enabledProviders {
				args = append(args, provider)
			}
		}
	}
	var count int64
	if s.mysql {
		var locked string
		// MySQL forbids reading the target account table in a DELETE subquery.
		// The owner's lock protects the count rule between the read and delete.
		err = tx.QueryRowContext(ctx, `SELECT "id"`+where+` FOR UPDATE`, args...).Scan(&locked)
		if err == nil {
			result, deleteErr := tx.ExecContext(ctx, `DELETE FROM "account" WHERE "id" = ? AND "user_id" = ?`, locked, userID)
			if deleteErr != nil {
				return false, false, deleteErr
			}
			count, err = result.RowsAffected()
		} else if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
	} else {
		result, err := tx.ExecContext(ctx, `DELETE`+where, args...)
		if err != nil {
			return false, false, err
		}
		count, err = result.RowsAffected()
	}
	if err != nil {
		return false, false, err
	}
	if count == 0 && (!s.options.AllowUnlinkingAll || enabledProviders != nil) {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN "id" = ? THEN 1 END) > 0
			FROM "account" WHERE "user_id" = ?`, accountID, userID).Scan(&count, &exists); err != nil {
			return false, false, err
		}
		return false, count == 1 && !s.options.AllowUnlinkingAll || exists && enabledProviders != nil, nil
	}
	return count == 1, false, tx.Commit()
}

func (s *Service) updateUser(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	input := readAuthObject(w, r)
	if input == nil {
		return
	}
	found := s.sensitiveSession(w, r)
	if found == nil {
		return
	}
	if authJSONTruthy(input["email"]) {
		reject(w, http.StatusBadRequest, "EMAIL_CAN_NOT_BE_UPDATED", "Email can not be updated")
		return
	}
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	for _, field := range []string{"deletedAt", "deletedBy", "disabledAt", "lastDisabledAt", "kind", "description", "twoFactorEnabled"} {
		if authJSONTruthy(input[field]) {
			reject(w, http.StatusBadRequest, "FIELD_NOT_ALLOWED", field+" is not allowed to be set")
			return
		}
	}
	var sets []string
	var args []any
	var usernameChanged bool
	var username string
	for _, field := range []string{"name", "image", "username"} {
		raw, exists := input[field]
		if !exists {
			continue
		}
		if field == "username" && (policy.usernameDisabled || policy.passwordDisabled) {
			if authJSONTruthy(raw) {
				reject(w, http.StatusBadRequest, "FIELD_NOT_ALLOWED", "username is not allowed to be set")
				return
			}
			continue
		}
		var value *string
		if json.Unmarshal(raw, &value) != nil || value == nil && field == "name" {
			reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
			return
		}
		if field == "username" && value != nil {
			if !s.validateUsernameWithStatus(w, *value, http.StatusBadRequest) {
				return
			}
			username = s.normalizeUsername(*value)
			usernameChanged = true
			value = &username
		}
		sets = append(sets, `"`+field+`" = ?`)
		args = append(args, value)
	}
	if len(sets) == 0 {
		noAuthUpdates(w)
		return
	}
	if usernameChanged {
		taken, err := s.usernameTaken(r.Context(), found.User.ID, username)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if taken {
			rejectUsernameTaken(w)
			return
		}
	}
	sets = append(sets, `"updated_at" = ?`)
	args = append(args, s.dateValue(s.now()))
	updated, err := s.updateUserFields(r.Context(), strings.Join(sets, ", "), found.User.ID, found.Session.ID, args)
	if err != nil {
		if usernameChanged {
			if taken, lookupErr := s.usernameTaken(r.Context(), found.User.ID, username); lookupErr == nil && taken {
				rejectUsernameTaken(w)
				return
			}
		}
		apierror.Write(w, r, err)
		return
	}
	if !updated {
		reject(w, http.StatusUnauthorized, "UNAUTHORIZED", "Unauthorized")
		return
	}
	remember := s.signedRequestCookie(r.Header, "dont_remember") == ""
	s.setSessionCookies(w, r, found.Session.Token, remember, policy)
	authOperationOK(w)
}

func (s *Service) updateUserFields(ctx context.Context, sets, userID, sessionID string, args []any) (bool, error) {
	args = append(args, userID, sessionID)
	where := ` WHERE u."id" = ? AND ` + person + ` AND EXISTS (SELECT 1 FROM "session" WHERE "id" = ? AND "user_id" = u."id")`
	if !s.mysql && !s.oracle && !s.sharedSessions() {
		query := `UPDATE "user" AS u SET ` + sets + where
		result, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return false, err
		}
		count, err := result.RowsAffected()
		return count != 0, err
	}
	// MySQL counts changed rows, so lock the eligible owner before applying
	// the update. Repeating an update within the same millisecond is valid.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := lockAuthOwner(ctx, tx, userID); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if s.sharedSessions() {
		ok, err := s.hasActiveSession(ctx, tx, userID, sessionID)
		if err != nil || !ok {
			return false, err
		}
	} else {
		var id string
		err = tx.QueryRowContext(ctx, `SELECT "id" FROM "session" WHERE "id" = ? AND "user_id" = ? FOR UPDATE`, sessionID, userID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE "user" SET `+sets+` WHERE "id" = ?`, args[:len(args)-1]...); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func authJSONTruthy(raw json.RawMessage) bool {
	var value any
	_ = json.Unmarshal(raw, &value)
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case float64:
		return value != 0
	default:
		return true
	}
}

func (s *Service) usernameTaken(ctx context.Context, userID, username string) (bool, error) {
	var taken bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "user" WHERE "username" = ? AND "id" <> ?)`, username, userID).Scan(&taken)
	return taken, err
}

func rejectUsernameTaken(w http.ResponseWriter) {
	reject(w, http.StatusBadRequest, "USERNAME_IS_ALREADY_TAKEN", "Username is already taken. Please try another.")
}

func (s *Service) disabledDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	var input struct{ CallbackURL, Password, Token *string }
	if readAuthJSON(w, r, &input) && s.sensitiveSession(w, r) != nil {
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *Service) disabledDeleteUserCallback(w http.ResponseWriter, r *http.Request) {
	if !r.URL.Query().Has("token") {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
		return
	}
	if s.authLinkCallback(w, r, r.URL.Query().Get("callbackURL"), "callbackURL") {
		reject(w, http.StatusNotFound, "NOT_FOUND", "Not found")
	}
}

func (s *Service) providerAccount(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	input := readAuthObject(w, r)
	if input == nil {
		return
	}
	accountID, ok := parseProviderAccountBody(w, input)
	if !ok {
		return
	}
	found, err := s.activeSession(r)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if found == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if accountID == nil {
		reject(w, http.StatusBadRequest, "ACCOUNT_NOT_FOUND", "Account not found")
		return
	}
	var provider string
	err = s.db.QueryRowContext(r.Context(), `SELECT "provider_id" FROM "account" WHERE "id" = ? AND "user_id" = ?`, *accountID, found.User.ID).Scan(&provider)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		reject(w, http.StatusBadRequest, "ACCOUNT_NOT_FOUND", "Account not found")
	case err != nil:
		apierror.Write(w, r, err)
	default:
		if s.options.ProviderAccountOperation != nil {
			operation := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
			result, handled, err := s.options.ProviderAccountOperation(r, operation, provider, *accountID, found.User.ID)
			if err != nil {
				var failure *apierror.Error
				if errors.As(err, &failure) {
					payload := failure.Payload("")
					reject(w, failure.HTTPStatus(), payload.Reason, payload.Message)
				} else {
					apierror.Write(w, r, err)
				}
				return
			}
			if handled {
				w.Header().Set("Cache-Control", "no-store")
				respond(w, http.StatusOK, result)
				return
			}
		}
		reject(w, http.StatusBadRequest, "PROVIDER_NOT_SUPPORTED", "Provider "+provider+" is not supported.")
	}
}

func (s *Service) providerAccountInfo(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if len(query["accountId"]) != 1 || len(query["userId"]) > 1 || len(query) > 1 && (len(query) != 2 || !query.Has("userId")) {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "[query] Invalid input")
		return
	}
	// The deployed NocoBase account-state hook adds this flag, which the strict Better Auth query schema rejects.
	reject(w, http.StatusBadRequest, "VALIDATION_ERROR", `[query] Unrecognized key: "disableCookieCache"`)
}

func parseProviderAccountBody(w http.ResponseWriter, input map[string]json.RawMessage) (*string, bool) {
	var accountID, userID *string
	if raw, exists := input["userId"]; exists && (json.Unmarshal(raw, &userID) != nil || userID == nil) {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "[body] Invalid input")
		return nil, false
	}
	count := 1
	if userID != nil {
		count++
	}
	if len(input) == count {
		if raw, exists := input["accountId"]; exists && json.Unmarshal(raw, &accountID) == nil && accountID != nil {
			return accountID, true
		}
		var useCookie bool
		if raw, exists := input["useAccountCookie"]; exists && json.Unmarshal(raw, &useCookie) == nil && useCookie {
			return nil, true
		}
	}
	reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "[body] Invalid input")
	return nil, false
}
