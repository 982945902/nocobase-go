package host

import (
	"context"
	"errors"
	"slices"
	"time"
)

// AccessProviders is populated by trusted application providers during boot.
type AccessProviders struct {
	repos []RepoProvider
	npm   []NPMProvider
}

func (a *AccessProviders) RegisterRepo(p RepoProvider) error {
	if p.Key == "" || p.ForRun == nil || slices.ContainsFunc(a.repos, func(v RepoProvider) bool { return v.Key == p.Key }) {
		return errors.New("invalid or duplicate repository provider")
	}
	a.repos = append(a.repos, p)
	return nil
}
func (a *AccessProviders) RegisterNPM(p NPMProvider) error {
	if p.Key == "" || p.Issue == nil || slices.ContainsFunc(a.npm, func(v NPMProvider) bool { return v.Key == p.Key }) {
		return errors.New("invalid or duplicate npm provider")
	}
	a.npm = append(a.npm, p)
	return nil
}
func (a *AccessProviders) Repos() []RepoProvider {
	if a == nil {
		return nil
	}
	return a.repos
}
func (a *AccessProviders) NPM() []NPMProvider {
	if a == nil {
		return nil
	}
	return a.npm
}

type RepoProvider struct {
	Key     string
	Prepare func(context.Context, RepoRequest) (any, error)
	ForRun  func(context.Context, SubjectConnection, RepoRequest, any) (*RunGit, error)
	Discard func(context.Context, any)
	Issue   func(context.Context, GitRequest) (*GitGrant, error)
}
type RepoRequest struct {
	Run                         map[string]any
	RunnerID, ResponsibleUserID string
	OnDemand, Tools, ReadOnly   bool
	Inputs                      []SubjectInput
	Repos                       []Repository
}
type Repository struct {
	Kind              string `json:"kind,omitempty"`
	URL               string `json:"url"`
	Path              string `json:"path"`
	Branch            string `json:"branch"`
	DefaultBranch     string `json:"defaultBranch"`
	Name              string `json:"name,omitempty"`
	InitPrompt        string `json:"initPrompt,omitempty"`
	Initial           bool   `json:"initial,omitempty"`
	InitializeIfEmpty bool   `json:"initializeIfEmpty,omitempty"`
}

type RepoAccessError struct {
	Denied        bool
	Message, Code string
	RetryAt       time.Time
	Params        map[string]any
}

func (e *RepoAccessError) Error() string { return e.Message }

type GitRequest struct {
	Run                              map[string]any
	RunnerID, ResponsibleUserID, URL string
	Attempt                          int
	Refresh                          bool
}
type GitGrant struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	ExpiresAt string `json:"expiresAt"`
}
type RepoCredential struct {
	URL string `json:"url"`
	GitGrant
}
type RepoSSH struct {
	URL        string `json:"url"`
	PrivateKey string `json:"privateKey"`
	KnownHosts string `json:"knownHosts"`
}
type GitAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}
type GitTool struct {
	Bin string         `json:"bin"`
	URL string         `json:"url"`
	Env map[string]any `json:"env"`
}
type RunGit struct {
	Author      *GitAuthor       `json:"author,omitempty"`
	Trailers    []string         `json:"trailers,omitempty"`
	Credentials []RepoCredential `json:"credentials,omitempty"`
	OnDemand    []string         `json:"onDemand,omitempty"`
	SSH         []RepoSSH        `json:"ssh,omitempty"`
	Tools       []GitTool        `json:"tools,omitempty"`
}
type NPMProvider struct {
	Key   string
	Issue func(context.Context, NPMRequest) (string, error)
}
type NPMRequest struct {
	Run                       map[string]any
	RunnerID, Reason, Package string
	Attempt                   int
}
