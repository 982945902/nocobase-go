package online

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/authorization"
)

const (
	AgentsView = "agents.agents/view"
	RunSelf    = "agents.runs/self"
)

type lease struct {
	execution *Execution
	expires   time.Time
}

// RoutePolicy is supplied by a route, never by a request. Only explicitly
// opted-in routes may accept an OnlineAgent identity.
type RoutePolicy struct {
	Accept                   bool
	Action                   string
	RequiresAll, RequiresAny []string
}

type Identity struct {
	UserID, ExecutionID, ConversationID, AgentID string
	ExpiresAt                                    time.Time
	Permissions                                  *authorization.Permissions
}

// Admit recognizes only OnlineAgent credentials. A recognized invalid or
// denied credential is terminal and must never fall through to person auth.
func (s *Service) Admit(r *http.Request, policy RoutePolicy) (*Identity, error) {
	values := r.Header.Values(TokenHeader)
	if len(values) == 0 || !slices.ContainsFunc(values, IsToken) {
		return nil, nil
	}
	if len(values) != 1 || len(values[0]) != len(tokenPrefix)+base64.RawURLEncoding.EncodedLen(32) {
		return nil, invalidToken()
	}
	key := sha256.Sum256([]byte(values[0]))
	s.mu.Lock()
	entry, valid := s.leaseLocked(key)
	s.mu.Unlock()
	if !valid {
		return nil, invalidToken()
	}
	if !policy.Accept {
		return nil, denied()
	}
	identity, err := s.identity(r.Context(), entry.execution.start, entry.expires)
	if err != nil {
		return nil, err
	}
	if !policy.allowed(r.Context(), identity.Permissions) {
		return nil, denied()
	}
	// Permission resolution performs database I/O while release and expiry
	// remain independent. Recheck before handing admission to the route.
	s.mu.Lock()
	current, valid := s.leaseLocked(key)
	s.mu.Unlock()
	if !valid || current != entry {
		return nil, invalidToken()
	}
	return identity, nil
}

func (s *Service) leaseLocked(key [sha256.Size]byte) (lease, bool) {
	entry, ok := s.leases[key]
	if ok && !s.now().Before(entry.expires) {
		delete(s.leases, key)
		ok = false
	}
	return entry, ok
}

// token creates the lease lazily for application command dispatch. Plaintext
// is held only by the execution dispatch closure and its request header.
func (e *Execution) token() (string, error) {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString(entropy[:])
	key := sha256.Sum256([]byte(token))
	s := e.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.closed || e.ctx.Err() != nil {
		return "", invalidToken()
	}
	now := s.now()
	for old, entry := range s.leases {
		if !now.Before(entry.expires) {
			delete(s.leases, old)
		}
	}
	if !e.expires.IsZero() {
		return "", invalidToken()
	}
	e.digest, e.expires = key, now.Add(s.ttl)
	s.leases[key] = lease{execution: e, expires: e.expires}
	return token, nil
}

func (s *Service) person(ctx context.Context, id string) (*authorization.Permissions, error) {
	return s.host.Authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: id})
}

func (s *Service) agent(ctx context.Context, start Start, person *authorization.Permissions) (map[string]any, error) {
	if start.AgentID == "" {
		return nil, nil
	}
	agent, err := roster.Get(ctx, s.host.DB, start.AgentID)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		if start.OptionalAgent {
			return nil, nil
		}
		return nil, invalidToken()
	}
	if agent["status"] != "enabled" || !roster.MayChat(agent, person) {
		return nil, invalidToken()
	}
	return agent, nil
}

func (s *Service) identity(ctx context.Context, start Start, expires time.Time) (*Identity, error) {
	person, err := s.person(ctx, start.UserID)
	if err != nil {
		return nil, err
	}
	agent, err := s.agent(ctx, start, person)
	if err != nil {
		return nil, err
	}
	actions, _ := agent["actions"].([]string)
	follows := agent == nil || agent["actionScope"] == "caller_business"
	registered := s.host.Authz.RegisteredActions()
	allowed := func(check authorization.Check) bool {
		options, exists := registered[check]
		if !exists || check.Resource.Type != "resource" || !options.CredentialAllowed || options.HumanOnly {
			return false
		}
		if follows {
			return options.FollowsCaller(check)
		}
		return slices.Contains(actions, check.Resource.ID+"/"+check.Action)
	}
	permissions, err := s.host.Authz.ResolveCredential(ctx, person.Principal(), authorization.CredentialScope{
		Allows: allowed,
		Explicit: func(check authorization.Check) bool {
			return !follows && slices.Contains(actions, check.Resource.ID+"/"+check.Action)
		},
		// The caller's rules and grants still restrict records. The agent's
		// definition can grant an action, but has no separate record grants.
		Records: func(authorization.Check, string) (authorization.RecordLimit, error) {
			return authorization.RecordLimit{All: true}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return &Identity{UserID: start.UserID, ExecutionID: start.ExecutionID, ConversationID: start.ConversationID, AgentID: start.AgentID, ExpiresAt: expires, Permissions: permissions}, nil
}

func (policy RoutePolicy) allowed(ctx context.Context, permissions *authorization.Permissions) bool {
	can := func(key string) bool {
		at := strings.LastIndexByte(key, '/')
		return at > 0 && at+1 < len(key) && permissions.Can(ctx, authorization.ActionAccess(key[:at], key[at+1:]))
	}
	if policy.Action != "" && policy.Action != AgentsView && policy.Action != RunSelf && !can(policy.Action) {
		return false
	}
	for _, action := range policy.RequiresAll {
		if !can(action) {
			return false
		}
	}
	return len(policy.RequiresAny) == 0 || slices.ContainsFunc(policy.RequiresAny, can)
}
