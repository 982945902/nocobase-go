package apikeys

import (
	"context"

	"nocobase.local/server/internal/authorization"
)

// LegacyOwnKeyPolicy supplies the personal-key rules for issuance through Better Auth.
func (s *Service) LegacyOwnKeyPolicy(ctx context.Context, userID string) (mayCreate, allowSameAsMe bool, idleDays int, err error) {
	permissions, err := s.acl.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: userID})
	if err != nil {
		return false, false, 0, err
	}
	if !permissions.Can(ctx, personalCreate) {
		return false, false, 0, nil
	}
	rules, err := s.rules(ctx)
	return true, rules.AllowSameAsMe, rules.IdleDays, err
}
