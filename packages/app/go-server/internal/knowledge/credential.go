package knowledge

import (
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
)

const runTokenHeader = "X-Nocobase-Run-Token"

type credentialGrants struct {
	all, related [Manage + 1]bool
}

func (g credentialGrants) allowsRoute(need Level) bool {
	return g.all[need] || g.related[need] || need == Edit && (g.all[Manage] || g.related[Manage])
}

func credentialForbidden() error {
	return apierror.New(apierror.Options{
		Status: apierror.PermissionDenied, Domain: "authentication", Reason: "SCOPED_KEY_FORBIDDEN",
		Message: "This credential cannot perform the Knowledge operation.",
	})
}

func (r *request) authenticate(need Level, ticket bool) error {
	if ticket {
		return nil
	}
	h := r.s.h
	if h.ResolveOnline != nil {
		identity, err := h.ResolveOnline(r.Request, need != NoAccess)
		if err != nil {
			return err
		}
		if identity != nil {
			if need == NoAccess {
				return credentialForbidden()
			}
			for level := Edit; level <= Manage; level++ {
				r.grants.all[level] = identity.Permissions.Can(r.ctx, authorization.ActionAccess("kb.knowledge", levelNames[level]+".all"))
				r.grants.related[level] = identity.Permissions.Can(r.ctx, authorization.ActionAccess("kb.knowledge", levelNames[level]+".related"))
			}
			if need >= Edit && !r.grants.allowsRoute(need) {
				return credentialForbidden()
			}
			r.actor = authorization.Principal{Type: "online-agent", ID: identity.ExecutionID}
			return r.identifyAgent(identity.Permissions.Principal())
		}
	}
	if h.ResolveRun != nil {
		runID, principal, actions, err := h.ResolveRun(r.Request)
		if err != nil {
			return err
		}
		if runID != "" {
			if need == NoAccess {
				return credentialForbidden()
			}
			for _, action := range actions {
				name, ok := strings.CutPrefix(action, "kb.knowledge/")
				if !ok {
					continue
				}
				levelName, scope, _ := strings.Cut(name, ".")
				level := parseLevel(levelName)
				switch scope {
				case "all":
					r.grants.all[level] = true
				case "related":
					r.grants.related[level] = true
				}
			}
			if !r.grants.allowsRoute(need) {
				return credentialForbidden()
			}
			var agentID string
			if err := r.db.QueryRowContext(r.ctx, `SELECT agent_id FROM ag_runs WHERE id=?`, runID).Scan(&agentID); err != nil {
				return err
			}
			r.actor = authorization.Principal{Type: "agent", ID: agentID}
			r.runID, r.runAction = runID, need
			return r.identifyAgent(principal)
		}
	}
	// Recognized token schemes cannot fall through in a host without their resolver.
	for _, token := range r.Header.Values(runTokenHeader) {
		if strings.HasPrefix(token, "fgo_") || strings.HasPrefix(token, "fgr_") {
			return failure(401, "RUN_TOKEN_INVALID", "The agent credential is not valid.")
		}
	}
	authenticate := h.Person
	path := r.URL.Path
	if h.Permissions != nil && (strings.HasPrefix(path, "/api/knowledge/indexingSettings") || path == "/api/knowledge/embeddingModels" || path == "/api/knowledge/indexingInstances") {
		authenticate = h.Permissions
	}
	permissions, err := authenticate(r.Request)
	if err != nil {
		return err
	}
	return r.identify(permissions)
}

func (r *request) identifyAgent(principal authorization.Principal) error {
	// Credential permissions decide the ceiling; the holder's live permissions
	// and the document ACL still decide what the credential can access below it.
	permissions, err := r.s.h.Authz.Resolve(r.ctx, principal)
	if err != nil {
		return err
	}
	if err := r.identify(permissions); err != nil {
		return err
	}
	if scope := audit.ScopeFrom(r.ctx); scope != nil {
		actor := audit.Actor{Type: r.actor.Type, UserID: r.id, RunID: r.runID}
		if r.actor.Type == "online-agent" {
			actor.RunID = r.actor.ID
		}
		scope.Actor = actor
	}
	return nil
}

func (r *request) spaceGrant(ref Space, level Level) (bool, error) {
	if r.grants.all[level] || level == Edit && r.grants.all[Manage] {
		return true, nil
	}
	if provider, ok := r.s.options.Access.(RelatedAccessProvider); ok {
		if r.grants.related[level] {
			allowed, err := provider.RelatedSpace(r.ctx, r.permissions.Principal(), ref, level)
			if err != nil || allowed {
				return allowed, err
			}
		}
		if level == Edit && r.grants.related[Manage] {
			return provider.RelatedSpace(r.ctx, r.permissions.Principal(), ref, Manage)
		}
	}
	return false, nil
}

func (r *request) accessCeiling(ref Space) (Level, error) {
	if r.actor.ID == "" {
		return Manage, nil
	}
	if r.runAction == Read || r.runAction == Propose {
		allowed, err := r.spaceGrant(ref, r.runAction)
		if err != nil || !allowed {
			return NoAccess, err
		}
	}
	for level := Manage; level >= Edit; level-- {
		allowed, err := r.spaceGrant(ref, level)
		if err != nil {
			return NoAccess, err
		}
		if allowed {
			return level, nil
		}
	}
	return Propose, nil
}

func (r *request) authorIdentity() authorization.Principal {
	if r.actor.ID != "" {
		return r.actor
	}
	return authorization.Principal{Type: authorization.UserPrincipal, ID: r.id}
}
