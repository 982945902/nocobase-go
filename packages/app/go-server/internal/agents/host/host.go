// Package host contains the application services consumed by Agents routes.
package host

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/config"
	"nocobase.local/server/internal/drive"
	"nocobase.local/server/internal/inapp"
	"nocobase.local/server/internal/jobs"
	"nocobase.local/server/internal/mailtransport"
	"nocobase.local/server/internal/realtime"
	"nocobase.local/server/internal/scheduler"
)

// OnlineIdentity contains the execution identity and effective permissions admitted by the host.
type OnlineIdentity struct {
	ExecutionID string
	Permissions *authorization.Permissions
}

// SubjectConnection reads the caller's transaction when a run is enqueued or claimed.
type SubjectConnection interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type SubjectIdentityInput struct {
	SubjectID, AgentID, ActorUserID, CausedByRunID, CommentExecution string
	Inputs                                                           []SubjectInput
}

type SubjectInput struct {
	ID, At                                    string
	Type, ActorKind, ActorID, ActorName, Text string
	Payload                                   any
}

// A nil identity leaves the caller's choice in effect. An empty actor refuses execution.
type SubjectIdentity struct {
	ActorUserID, Reason string
}

// Responsibility reads the owner and an opaque assignment version in one snapshot.
// Comment subjects must change the version whenever responsibility is reassigned.
type Responsibility struct {
	UserID, AssignmentKey string
}

type SubjectClaim struct {
	Run, Agent, Runner map[string]any
	Inputs             []SubjectInput
	CLI, AppName       string
	ResumeSessionID    string
	FreshSession       bool
}

type SubjectRejection struct{ Reason, Detail string }

// Select by ID only. An input being considered for append has no ID yet.
type SubjectSelection func(context.Context, SubjectConnection, SubjectClaim) ([]string, error)

type SubjectGuidance struct {
	Rules       []string
	WhenBlocked *string
}

type SubjectDir struct {
	Repository
	RunnerID string `json:"runnerId"`
	ScopeID  string `json:"scopeId"`
}

type SubjectScope struct{ Scope, ScopeID string }

type SubjectBrief struct {
	StartFresh                           bool
	Dirs                                 []SubjectDir
	Scopes                               []SubjectScope
	Data                                 map[string]any
	Effort                               *string // nil inherits the Agent entry; an empty value uses the tool default.
	Title, URL                           string
	BriefLayout                          string
	Guidance                             *SubjectGuidance
	Noun, Key, WorkspaceKey              string
	System                               *string
	Task, Context, Turn, PreviousSummary string
	Fresh, Resumed, RecoveryContext      string
	ReadOnly                             bool
}

type SubjectWorkspaces struct {
	ResolveKeys func(context.Context, SubjectConnection, []string) (map[string][]string, error)
	Settled     func(context.Context, SubjectConnection, []string) (map[string]bool, error)
}

type SubjectBinding struct {
	RequireResourceGrant        bool
	RecoveryIndependent         bool
	Workspaces                  *SubjectWorkspaces
	QuotaWait                   bool
	OnQuotaWait, OnQuotaResumed func(context.Context, SubjectConnection, map[string]any) error
	Assemble                    func(context.Context, SubjectConnection, SubjectClaim) (SubjectBrief, error)
	SessionPolicy               func(SubjectClaim) string
	ActsAs                      func(context.Context, SubjectConnection, SubjectIdentityInput) (*SubjectIdentity, error)
	Responsibility              func(context.Context, SubjectConnection, string) (Responsibility, error)
	Admit                       func(context.Context, SubjectConnection, SubjectClaim) (*SubjectRejection, error)
	AssembleInputs              SubjectSelection
	SelectInputs                SubjectSelection
}

type Host struct {
	OnRunOutput       func(string, string, int, agentprotocol.Output, func(*agentprotocol.OutputFilter) string)
	Events            *EventBus
	Work              WorkSignal
	Access            *AccessProviders
	Subjects          map[string]SubjectBinding // Registered before serving requests.
	SelectionPolicies map[string]func(context.Context, SubjectConnection, map[string]any) (time.Duration, error)
	ResolveRun        func(*http.Request) (string, authorization.Principal, []string, error)
	ResolveOnline     func(*http.Request, bool) (*OnlineIdentity, error)
	KnowledgePrompt   func(context.Context, string) (string, error)
	OnRunChanged      func(context.Context, *Host, string) error
	ScopeAccess       func(context.Context, string, string, string) (bool, bool, error)
	DB                *sql.DB
	Config            config.Config
	RunnerCLI         string
	Authz             *authorization.Service
	Principal         func(*http.Request) (authorization.Principal, error)
	Permissions       func(*http.Request) (*authorization.Permissions, error)
	Sockets           *realtime.Service
	Inbox             *inapp.Store
	Scheduler         *scheduler.Service
	Jobs              *jobs.Service
	Drive             *drive.Service
	MailProviders     *mailtransport.Registry
	GenerateID        func() (string, error)
}

// Person requires a browser session. A scoped key is only valid on endpoints
// that explicitly resolve Permissions and check the credential ceiling.
func (h *Host) Person(r *http.Request) (*authorization.Permissions, error) {
	principal, err := h.Principal(r)
	if err != nil {
		return nil, err
	}
	return h.Authz.Resolve(r.Context(), principal)
}
