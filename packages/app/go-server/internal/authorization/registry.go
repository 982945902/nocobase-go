package authorization

import (
	"context"
	"slices"

	"nocobase.local/server/internal/audit"
)

// RootPermissionSet identifies the configured unrestricted permission set.
func (s *Service) RootPermissionSet() string { return s.rootSet }

// Principal returns the authenticated holder for this request.
func (p *Permissions) Principal() Principal { return p.principal }

// SetAuditScope records the verified principal and its resolved permission sets.
func (p *Permissions) SetAuditScope(ctx context.Context) {
	p.principal.SetAuditScope(ctx)
	if scope := audit.ScopeFrom(ctx); scope != nil {
		scope.Roles = p.sets
	}
}

// SetAuditScope records a verified principal if a credential has not supplied an actor.
func (p Principal) SetAuditScope(ctx context.Context) {
	if scope := audit.ScopeFrom(ctx); scope != nil && scope.Actor.Type == "" && p.Type == UserPrincipal && p.ID != "" {
		scope.Actor = audit.Actor{Type: "user", UserID: p.ID}
	}
}

// Subjects returns the effective subject memberships including the principal.
func (p *Permissions) Subjects() ([]Subject, error) {
	return decodeArray[Subject](p.subjects)
}

// IsCredential reports whether authorization is restricted to an API key scope.
func (p *Permissions) IsCredential() bool { return p.credential != nil }

// CredentialFollowsPerson reports whether the request uses a verified personal key in Same as me mode.
func (p *Permissions) CredentialFollowsPerson() bool {
	return p.credential != nil && p.credential.FollowsPerson && !p.credential.Personless
}

// RegisteredActions returns an independent snapshot of the action catalogue.
func (s *Service) RegisteredActions() map[Check]ActionOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	actions := make(map[Check]ActionOptions, len(s.actions))
	for check, options := range s.actions {
		actions[check] = cloneOptions(options)
	}
	return actions
}

// HasResource reports whether a resource or its legacy name is already owned.
func (s *Service) HasResource(resource Resource) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for check := range s.actions {
		if check.Resource == resource {
			return true
		}
	}
	for alias := range s.aliases {
		if alias.Resource == resource {
			return true
		}
	}
	return false
}

// LookupAction resolves an exact registered action or one of its legacy aliases.
func (s *Service) LookupAction(check Check) (ActionOptions, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	options, ok := s.actions[s.normalize(check)]
	return cloneOptions(options), ok
}

func cloneOptions(options ActionOptions) ActionOptions {
	options.Requires = slices.Clone(options.Requires)
	options.Aliases = slices.Clone(options.Aliases)
	options.RecordAccess = slices.Clone(options.RecordAccess)
	options.DefaultFor = slices.Clone(options.DefaultFor)
	options.PageLinks = clonePageLinks(options.PageLinks)
	options.DataScopes = slices.Clone(options.DataScopes)
	for i := range options.DataScopes {
		options.DataScopes[i].RecordAccess = slices.Clone(options.DataScopes[i].RecordAccess)
	}
	return options
}

func clonePageLinks(links []PageLink) []PageLink {
	links = slices.Clone(links)
	for i, link := range links {
		if link.LinkPage != nil {
			value := *link.LinkPage
			links[i].LinkPage = &value
		}
	}
	return links
}

// HasSubjectSource reports whether an extension supplies the given subject type.
func (s *Service) HasSubjectSource(kind string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, exists := s.subjectSources[kind]
	return exists
}

// SubjectsFor returns the membership used by authorization, including the principal.
func (s *Service) SubjectsFor(ctx context.Context, principal Principal) ([]Subject, error) {
	if principal.Type == UserPrincipal {
		return s.subjectsForUser(ctx, principal)
	}
	return []Subject{{Type: principal.Type, ID: principal.ID}}, nil
}

// ValidGrantPolicy checks a stored policy against the same schema used to authorize it.
func ValidGrantPolicy(raw []byte, check Check, options ActionOptions) bool {
	_, ok := grantSelections(raw, check, options)
	return ok
}
