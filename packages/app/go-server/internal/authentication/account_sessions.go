package authentication

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"nocobase.local/server/internal/apierror"
)

func (s *Service) registerAccountOperations(mux *http.ServeMux) {
	s.registerAuthRoute(mux, "GET /api/auth/list-sessions", s.listSessions)
	s.registerAuthRoute(mux, "POST /api/auth/revoke-session", s.revokeSessions("single"))
	s.registerAuthRoute(mux, "POST /api/auth/revoke-sessions", s.revokeSessions("all"))
	s.registerAuthRoute(mux, "POST /api/auth/revoke-other-sessions", s.revokeSessions("other"))
	s.registerAuthRoute(mux, "POST /api/auth/update-session", s.updateSession)
	s.registerAuthRoute(mux, "GET /api/auth/list-accounts", s.listAccounts)
	s.registerAuthRoute(mux, "POST /api/auth/unlink-account", s.unlinkAccount)
	s.registerAuthRoute(mux, "POST /api/auth/update-user", s.updateUser)
	s.registerAuthRoute(mux, "POST /api/auth/delete-user", s.disabledDeleteUser)
	s.registerAuthRoute(mux, "GET /api/auth/delete-user/callback", s.disabledDeleteUserCallback)
	s.registerAuthRoute(mux, "POST /api/auth/get-access-token", s.providerAccount)
	s.registerAuthRoute(mux, "POST /api/auth/refresh-token", s.providerAccount)
	s.registerAuthRoute(mux, "GET /api/auth/account-info", s.providerAccountInfo)
	s.registerAuthRoute(mux, "POST /api/auth/verify-password", s.verifyCurrentPassword)
}

func (s *Service) freshSession(w http.ResponseWriter, r *http.Request) *sessionResult {
	found := s.sensitiveSession(w, r)
	if found == nil {
		return nil
	}
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return nil
	}
	if policy.freshAge != 0 && s.now().Sub(found.Session.CreatedAt.Time) >= policy.freshAge {
		reject(w, http.StatusForbidden, "SESSION_NOT_FRESH", "Session is not fresh")
		return nil
	}
	return found
}

func (s *Service) activeExpiration(column string) string {
	if s.postgres || s.mysql || s.oracle {
		return column + " > ?"
	}
	return "julianday(" + column + ") > julianday(?)"
}

func (s *Service) listSessions(w http.ResponseWriter, r *http.Request) {
	found := s.freshSession(w, r)
	if found == nil {
		return
	}
	if s.sharedSessions() {
		policy, err := s.currentPolicy(r.Context(), s.db)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if policy.secondaryOnlySessions || s.options.preserveSessionInDatabase {
			values, err := s.activeCachedSessions(r.Context(), s.db, found.User.ID)
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			respond(w, http.StatusOK, values)
			return
		}
	}
	rows, err := s.db.QueryContext(r.Context(), `SELECT "id", "token", "user_id", "expires_at", "created_at", "updated_at", "ip_address", "user_agent"
		FROM "session" WHERE "user_id" = ? AND `+s.activeExpiration(`"expires_at"`), found.User.ID, s.dateValue(s.now()))
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	defer rows.Close()
	values := []session{}
	for rows.Next() {
		var ss session
		if err := rows.Scan(&ss.ID, &ss.Token, &ss.UserID, &ss.ExpiresAt, &ss.CreatedAt, &ss.UpdatedAt, &ss.IPAddress, &ss.UserAgent); err != nil {
			apierror.Write(w, r, err)
			return
		}
		values = append(values, ss)
	}
	if err := rows.Err(); err != nil {
		apierror.Write(w, r, err)
		return
	}
	respond(w, http.StatusOK, values)
}

func (s *Service) revokeSessions(mode string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkOrigin(w, r, false) {
			return
		}
		var input struct{ Token *string }
		if mode == "single" {
			if !readAuthJSON(w, r, &input) {
				return
			}
			if input.Token == nil {
				reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
				return
			}
		}
		found := s.sensitiveSession(w, r)
		if found == nil {
			return
		}
		if s.sharedSessions() {
			token := found.Session.Token
			if mode == "single" {
				token = *input.Token
			}
			revoked, err := s.revokeSharedRequest(r.Context(), found.User.ID, mode, token)
			if err != nil {
				apierror.Write(w, r, err)
				return
			}
			if s.options.OnSignOut != nil {
				disconnectSessions(r.Context(), s.options.OnSignOut, revoked)
			}
			authOperationOK(w)
			return
		}
		where := `"user_id" = ?`
		args := []any{found.User.ID}
		switch mode {
		case "single":
			tokenFilter, tokenArgs := s.exactAuthValue(`"token"`, *input.Token)
			where += ` AND ` + tokenFilter
			args = append(args, tokenArgs...)
		case "other":
			where += ` AND "id" <> ? AND ` + s.activeExpiration(`"expires_at"`)
			args = append(args, found.Session.ID, s.dateValue(s.now()))
		}
		if err := s.deleteOwnSessions(r, where, args, found.User.ID); err != nil {
			apierror.Write(w, r, err)
			return
		}
		authOperationOK(w)
	}
}

func (s *Service) deleteOwnSessions(r *http.Request, where string, args []any, userID string) error {
	ctx := r.Context()
	query := `DELETE FROM "session" WHERE ` + where
	if s.options.OnSignOut == nil {
		_, err := s.db.ExecContext(ctx, query, args...)
		return err
	}
	if s.mysql || s.oracle {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		revoked, err := deleteLockedSessions(ctx, tx, where, args...)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		disconnectSessions(ctx, s.options.OnSignOut, revoked)
		return nil
	}
	rows, err := s.db.QueryContext(ctx, query+` RETURNING "id"`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var revoked []Identity
	for rows.Next() {
		identity := Identity{UserID: userID}
		if err := rows.Scan(&identity.SessionID); err != nil {
			return err
		}
		revoked = append(revoked, identity)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	disconnectSessions(ctx, s.options.OnSignOut, revoked)
	return nil
}

func readAuthObject(w http.ResponseWriter, r *http.Request) map[string]json.RawMessage {
	var input map[string]json.RawMessage
	if !readAuthJSON(w, r, &input) {
		return nil
	}
	if input == nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
	}
	return input
}

func noAuthUpdates(w http.ResponseWriter) {
	respond(w, http.StatusBadRequest, map[string]string{"message": "No fields to update"})
}

func authOperationOK(w http.ResponseWriter) {
	respond(w, http.StatusOK, map[string]bool{"status": true})
}

func (s *Service) updateSession(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) || readAuthObject(w, r) == nil || s.sensitiveSession(w, r) == nil {
		return
	}
	// The stock session schema declares no client-writable additional fields.
	noAuthUpdates(w)
}

func (s *Service) verifyCurrentPassword(w http.ResponseWriter, r *http.Request) {
	if !s.checkOrigin(w, r, false) {
		return
	}
	var input struct{ Password *string }
	if !readAuthJSON(w, r, &input) {
		return
	}
	if input.Password == nil {
		reject(w, http.StatusBadRequest, "VALIDATION_ERROR", "Invalid request data")
		return
	}
	found := s.sensitiveSession(w, r)
	if found == nil {
		return
	}
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}
	if !allowAuthMutation(w, policy) {
		return
	}
	if passwordLength(*input.Password) > policy.maxPasswordLength {
		reject(w, http.StatusBadRequest, "PASSWORD_TOO_LONG", "Password too long")
		return
	}
	var hash sql.NullString
	if err := s.db.QueryRowContext(r.Context(), `SELECT a."password" FROM "account" a JOIN "user" u ON `+credential+` WHERE u."id" = ? AND `+person, found.User.ID).Scan(&hash); err != nil && err != sql.ErrNoRows {
		apierror.Write(w, r, err)
		return
	}
	if hash.String != "" {
		verified, err := s.verifyPassword(r.Context(), hash.String, *input.Password)
		if err != nil {
			apierror.Write(w, r, err)
			return
		}
		if verified {
			authOperationOK(w)
			return
		}
	}
	reject(w, http.StatusBadRequest, "INVALID_PASSWORD", "Invalid password")
}

func betterAuthFreshAge(value *time.Duration) time.Duration {
	if value != nil {
		return *value
	}
	return 24 * time.Hour
}
