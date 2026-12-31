package apikeys

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nocobase.local/server/internal/authorization"
)

// InspectedKey exposes scope and state without reading a secret or recording usage.
// Its decision context still applies the same credential ceilings as request authentication.
type InspectedKey struct {
	ID          string                `json:"keyId"`
	Holder      authorization.Subject `json:"holder"`
	State       string                `json:"state"`
	ExpiresAt   *string               `json:"expiresAt"`
	Personless  bool                  `json:"personless"`
	Permissions []authorization.Grant `json:"permissions"`
	Objects     map[string][]string   `json:"objects"`
	scope       *keyPermissions
}

func (s *Service) InspectKey(ctx context.Context, id string) (*InspectedKey, error) {
	key := &InspectedKey{ID: id, State: "active", Objects: map[string][]string{}}
	key.Holder.Type = authorization.UserPrincipal
	var enabled, active bool
	var stored sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT k."reference_id", k."permissions", k."enabled", k."expires_at",
		CASE WHEN u."kind" = 'service' THEN 1 ELSE 0 END,
		CASE WHEN `+activeHolder+` THEN 1 ELSE 0 END
		FROM "apikey" k LEFT JOIN "user" u ON u."id" = k."reference_id"
		WHERE k."id" = ? AND k."config_id" = 'default'`, id).
		Scan(&key.Holder.ID, &stored, &enabled, &key.ExpiresAt, &key.Personless, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	authenticatorEnabled, err := s.authenticatorEnabled(ctx)
	if err != nil {
		return nil, err
	}
	if !enabled || !active || !authenticatorEnabled {
		key.State = "disabled"
	}
	if key.ExpiresAt != nil {
		expires, err := parseTime(*key.ExpiresAt)
		if err != nil {
			return nil, err
		}
		normalized := stamp(expires)
		key.ExpiresAt = &normalized
		if key.State == "active" && !expires.After(time.Now()) {
			key.State = "expired"
		}
	}
	key.scope = decodePermissions(stored)
	if key.Personless && key.scope == nil {
		key.scope, err = s.systemPermissions(ctx, key.Holder.ID, s.db)
		if err != nil {
			return nil, err
		}
	}
	if key.scope != nil {
		key.Permissions = key.scope.Grants
		if key.scope.Objects != nil {
			key.Objects = key.scope.Objects
		}
	}
	return key, nil
}

func (s *Service) InspectionPermissions(ctx context.Context, key *InspectedKey) (*authorization.Permissions, error) {
	principal := authorization.Principal{Type: key.Holder.Type, ID: key.Holder.ID}
	return s.acl.ResolveCredential(ctx, principal, s.credentialScope(key.scope, key.Personless, principal.ID, key.ID))
}
