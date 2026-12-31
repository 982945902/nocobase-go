package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
)

var (
	errRepoDenied      = errors.New("the application denied access to this repository")
	errRepoUnavailable = errors.New("the application could not issue a repository credential")
)

type gitGrant struct {
	Username  string    `json:"username"`
	Password  string    `json:"password"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (g gitGrant) valid() bool {
	return g.Username != "" && g.Password != "" && !strings.ContainsAny(g.Username, "\r\n\x00:") && !strings.ContainsAny(g.Password, "\r\n\x00")
}
func (g gitGrant) basic() string {
	return base64.StdEncoding.EncodeToString([]byte(g.Username + ":" + g.Password))
}

type gitEntry struct {
	url        string
	fixed      bool
	grant      gitGrant
	stale      bool
	lastForced time.Time
}

// Entries belong to one attempt. Concurrent Git processes share only in-flight requests for the same URL.
type gitBroker struct {
	api      apiClient
	route    string
	attempt  int
	lost     context.CancelCauseFunc
	requests singleflight.Group
	mu       sync.Mutex
	entries  map[string]*gitEntry
	tools    map[string]hostTool
	ssh      map[sshTarget]*sshIdentity
	secrets  []string
	npm      npmCredential
	redact   atomic.Pointer[strings.Replacer]
}

func newGitBroker(api apiClient, o offer, contract checkoutGit, lost context.CancelCauseFunc) (*gitBroker, error) {
	b := &gitBroker{api: api, route: o.route(), attempt: o.Run.Attempt, lost: lost, entries: make(map[string]*gitEntry)}
	for _, raw := range contract.OnDemand {
		b.entries[raw] = &gitEntry{url: raw}
	}
	for _, c := range contract.Credentials {
		if b.entries[c.URL] != nil {
			continue
		}
		grant := gitGrant{Username: c.Username, Password: c.Password}
		if !grant.valid() {
			return nil, errRepoDenied
		}
		b.entries[c.URL] = &gitEntry{url: c.URL, fixed: true, grant: grant}
	}
	for raw, e := range b.entries {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" || !slices.ContainsFunc(o.Workspace.Dirs, func(d workspaceDir) bool { return d.Kind == "repo" && d.URL == raw }) {
			return nil, errRepoDenied
		}
		if e.fixed {
			b.remember(e.grant)
		}
	}
	if err := b.bindTools(contract.Tools); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *gitBroker) remember(g gitGrant) {
	if !slices.Contains(b.secrets, g.Password) {
		b.secrets = append(b.secrets, g.Password)
	}
	basic := g.basic()
	if !slices.Contains(b.secrets, basic) {
		b.secrets = append(b.secrets, basic)
	}
	b.redact.Store(redactor(b.secrets))
}

func (b *gitBroker) erase(raw, password string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entries[raw]
	if e == nil || e.fixed || password == "" || e.grant.Password != password {
		return false
	}
	e.grant = gitGrant{}
	e.stale = true
	return true
}

func (b *gitBroker) get(ctx context.Context, raw string) (gitGrant, error) {
	if err := context.Cause(ctx); err != nil {
		return gitGrant{}, err
	}
	e := b.entries[raw]
	if e == nil {
		return gitGrant{}, errRepoDenied
	}
	value, err, _ := b.requests.Do(raw, func() (any, error) {
		b.mu.Lock()
		if e.fixed || time.Until(e.grant.ExpiresAt) > 5*time.Minute {
			g := e.grant
			b.mu.Unlock()
			return g, nil
		}
		e.grant = gitGrant{}
		refresh := e.stale && time.Since(e.lastForced) >= time.Minute
		if refresh {
			e.lastForced = time.Now()
		}
		b.mu.Unlock()
		body := fields{"url": raw, "attempt": b.attempt}
		if refresh {
			body["refresh"] = true
		}
		issue, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var g gitGrant
		if err := b.api.post(issue, b.route+"gitCredentials", body, &g); err != nil {
			if lostWork(err) {
				b.lost(errReleased)
				return nil, errReleased
			}
			if transient(err) || hasReason(err, "REPO_ACCESS_UNAVAILABLE") {
				return nil, errRepoUnavailable
			}
			return nil, errRepoDenied
		}
		if !g.valid() || !g.ExpiresAt.After(time.Now()) {
			return nil, errRepoUnavailable
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		b.remember(g)
		e.grant = g
		e.stale = false
		return g, nil
	})
	if err != nil {
		return gitGrant{}, err
	}
	if err := context.Cause(ctx); err != nil {
		return gitGrant{}, err
	}
	return value.(gitGrant), nil
}

func (w *workspace) runRedactor() *strings.Replacer {
	if w.git.broker != nil {
		return w.git.broker.redact.Load()
	}
	return w.redact
}
