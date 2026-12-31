package authentication

import (
	"database/sql"
	"errors"
	"net/http"

	"nocobase.local/server/internal/apierror"
)

// RegisterExternalSignIn mounts a provider's sign-in endpoint with the host's
// disabled-path handling.
func (s *Service) RegisterExternalSignIn(mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	s.registerAuthRoute(mux, pattern, handler)
}

// PrepareExternalSignIn applies the same origin and rate limits as local sign-in.
func (s *Service) PrepareExternalSignIn(w http.ResponseWriter, r *http.Request) bool {
	if !s.checkOrigin(w, r, true) {
		return false
	}
	policy, err := s.currentPolicy(r.Context(), s.db)
	if err != nil {
		apierror.Write(w, r, err)
		return false
	}
	if cached, _ := r.Context().Value(requestPolicyKey{}).(*requestPolicy); cached == nil || cached.service != s {
		if !s.allowAttempt(w, r, policy) {
			return false
		}
	}
	return allowExternalSession(w, policy)
}

func allowExternalSession(w http.ResponseWriter, policy loginPolicy) bool {
	if policy.sessionUnsupported {
		reject(w, http.StatusForbidden, "AUTHENTICATION_POLICY_UNSUPPORTED", "This sign-in policy is unavailable")
		return false
	}
	return true
}

// FinishExternalSignIn issues the ordinary application session for a user the
// caller has already authenticated. A nil user with no error means a refusal was written.
func (s *Service) FinishExternalSignIn(w http.ResponseWriter, r *http.Request, userID string, remember bool) (any, error) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	policy, err := s.currentPolicy(ctx, tx)
	if err != nil || !allowExternalSession(w, policy) {
		return nil, err
	}
	var u user
	query := `SELECT ` + userFields + `, ` + s.factorEnabled + ` FROM "user" u WHERE u."id" = ?`
	if s.postgres {
		query += ` FOR UPDATE OF u`
	} else if s.mysql || s.oracle {
		query += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, query, userID).Scan(u.scanFields()...)
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, http.StatusForbidden, "ACCOUNT_DISABLED", "This account is disabled.")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Verification of a local email is a password sign-in policy. External sign-in
	// still enforces the local account's disabled, service, and second-factor state.
	if !allowUser(w, u, loginPolicy{}) {
		return nil, nil
	}
	value, err := s.newSession(r, u.ID, remember, policy.expiresIn)
	if err != nil {
		return nil, err
	}
	if err := s.storeSession(ctx, tx, *value); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	protocolIdentity(r, u.ID, "")
	s.setSessionCookies(w, r, value.Token, remember, policy)
	return struct {
		ID            string    `json:"id"`
		Name          string    `json:"name"`
		Email         string    `json:"email"`
		EmailVerified bool      `json:"emailVerified"`
		Image         *string   `json:"image"`
		Username      *string   `json:"username"`
		CreatedAt     timestamp `json:"createdAt"`
		UpdatedAt     timestamp `json:"updatedAt"`
	}{u.ID, u.Name, u.Email, u.EmailVerified, u.Image, u.Username, u.CreatedAt, u.UpdatedAt}, nil
}
