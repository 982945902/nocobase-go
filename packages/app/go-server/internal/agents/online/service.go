// Package online owns application-local OnlineAgent executions and credentials.
package online

import (
	"context"
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
)

const (
	TokenHeader = "X-Nocobase-Run-Token"
	tokenPrefix = "fgo_"
	defaultTTL  = 30 * time.Minute
)

// Options are fixed when the application creates its service.
type Options struct {
	TokenTTL    time.Duration
	Handler     http.Handler
	CommandName string
}

// Start identifies an execution selected by trusted application code.
// OptionalAgent permits a model-derived ID to be absent at admission. A real
// definition found when starting is always bound strictly for the execution.
type Start struct {
	UserID, ExecutionID, ConversationID string
	AgentID                             string
	OptionalAgent                       bool
	// SkillIDs is a server-resolved snapshot. Nil selects the team defaults.
	SkillIDs []string
	// HoldUntilClose keeps application shutdown waiting for the owning turn's
	// persistence after cancellation. The owner must always call Close.
	HoldUntilClose bool
}

type Service struct {
	host        *host.Host
	ttl         time.Duration
	now         func() time.Time
	handler     http.Handler
	commandName string

	mu         sync.Mutex
	closed     bool
	executions map[string]*Execution
	leases     map[[sha256.Size]byte]lease
}

func New(h *host.Host, options Options) *Service {
	ttl := options.TokenTTL
	if ttl <= 0 {
		ttl = defaultTTL
	}
	name := options.CommandName
	if name == "" {
		name = "nb"
	}
	return &Service{host: h, ttl: ttl, now: time.Now, handler: options.Handler, commandName: name, executions: make(map[string]*Execution), leases: make(map[[sha256.Size]byte]lease)}
}

// Execution tracks ongoing dispatches until they have actually returned.
// All mutable execution state is protected by the owning Service's mutex.
type Execution struct {
	service    *Service
	start      Start
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	closed     bool
	hold       bool
	working    int
	digest     [sha256.Size]byte
	expires    time.Time
	credential func() (string, error)
	prepare    func() (*sandbox, error)
}

func (s *Service) Begin(ctx context.Context, start Start) (*Execution, error) {
	if start.UserID == "" || start.ExecutionID == "" {
		return nil, failure(apierror.InvalidArgument, "ONLINE_AGENT_INVALID_EXECUTION", "An OnlineAgent execution requires a user and execution ID.")
	}
	if start.AgentID == "online" {
		start.AgentID = ""
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	permissions, err := s.person(ctx, start.UserID)
	if err != nil {
		return nil, err
	}
	agent, err := s.agent(ctx, start, permissions)
	if err != nil {
		return nil, err
	}
	if agent != nil {
		start.OptionalAgent = false
	}
	start.SkillIDs = slices.Clone(start.SkillIDs)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.executions[start.ExecutionID] != nil {
		return nil, failure(apierror.FailedPrecondition, "ONLINE_AGENT_EXECUTION_UNAVAILABLE", "The OnlineAgent execution is unavailable.")
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &Execution{service: s, start: start, ctx: ctx, cancel: cancel, done: make(chan struct{}), hold: start.HoldUntilClose}
	e.credential = sync.OnceValues(e.token)
	e.prepare = sync.OnceValues(func() (*sandbox, error) { return e.loadSandbox() })
	s.executions[start.ExecutionID] = e
	return e, nil
}

// Context is cancelled when the application or the owning turn stops.
func (e *Execution) Context() context.Context { return e.ctx }

func (e *Execution) enter(ctx context.Context) (context.Context, func(), error) {
	s := e.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.closed {
		return nil, nil, failure(apierror.FailedPrecondition, "ONLINE_AGENT_EXECUTION_CLOSED", "The OnlineAgent execution is closed.")
	}
	if err := e.ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	e.working++
	work, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.ctx, cancel)
	return work, func() {
		stop()
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		e.working--
		if e.closed && !e.hold && e.working == 0 {
			e.releaseLocked()
		}
	}, nil
}

func (e *Execution) releaseLocked() {
	delete(e.service.executions, e.start.ExecutionID)
	if !e.expires.IsZero() {
		delete(e.service.leases, e.digest)
	}
	e.credential = nil
	e.prepare = nil
	close(e.done)
}

func (e *Execution) closeLocked() {
	if e.closed {
		return
	}
	e.closed = true
	e.cancel()
	if !e.hold && e.working == 0 {
		e.releaseLocked()
	}
}

// Close cancels the execution. Its lease is released when the final in-flight
// dispatch returns, even if that dispatch needed time to respond to cancellation.
func (e *Execution) Close() {
	e.service.mu.Lock()
	defer e.service.mu.Unlock()
	wasHeld := e.hold
	e.hold = false
	if e.closed && wasHeld && e.working == 0 {
		e.releaseLocked()
	}
	e.closeLocked()
}

func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	done := make([]<-chan struct{}, 0, len(s.executions))
	for _, execution := range s.executions {
		done = append(done, execution.done)
		execution.closeLocked()
	}
	s.mu.Unlock()
	for _, signal := range done {
		select {
		case <-signal:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func IsToken(token string) bool { return strings.HasPrefix(token, tokenPrefix) }

func failure(status apierror.Status, reason, message string) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message})
}

func invalidToken() error {
	return failure(apierror.Unauthenticated, "ONLINE_AGENT_TOKEN_INVALID", "The OnlineAgent credential is invalid or expired.")
}

func denied() error {
	return failure(apierror.PermissionDenied, "ONLINE_AGENT_ACTION_DENIED", "The OnlineAgent cannot perform this action.")
}
