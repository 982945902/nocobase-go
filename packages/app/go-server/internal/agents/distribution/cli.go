package distribution

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/online"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
)

type command struct {
	ID          string   `json:"id"`
	Summary     string   `json:"summary"`
	Method      string   `json:"method"`
	Path        string   `json:"path"`
	Identities  []string `json:"identities"`
	Action      string   `json:"action"`
	RequiresAll []string `json:"requiresAll"`
	RequiresAny []string `json:"requiresAny"`
	raw         json.RawMessage
}

func (c *command) UnmarshalJSON(raw []byte) error {
	type fields command
	if err := json.Unmarshal(raw, (*fields)(c)); err != nil {
		return err
	}
	c.raw = slices.Clone(raw)
	return nil
}
func (c command) forBase(base string) (json.RawMessage, error) {
	if strings.HasPrefix(c.Path, base+"/api/") {
		return c.raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(c.raw, &fields); err != nil {
		return nil, err
	}
	fields["path"], _ = json.Marshal(base + apiPath(c.Path))
	return json.Marshal(fields)
}
func apiPath(value string) string {
	if parsed, err := url.Parse(value); err == nil && parsed.IsAbs() {
		value = parsed.Path
	}
	if index := strings.Index(value, "/api/"); index >= 0 {
		return value[index:]
	}
	return value
}

type module struct {
	ID          string          `json:"module"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Category    string          `json:"category"`
	Commands    json.RawMessage `json:"commands"`
	Actions     json.RawMessage `json:"actions"`
}
type matcher struct {
	method, module                string
	pattern                       *regexp.Regexp
	staticSegments, totalSegments int
	readOnly                      bool
}
type catalog struct {
	Version      int       `json:"version"`
	Commands     []command `json:"commands"`
	CLIModules   []module  `json:"cliModules"`
	MCPModules   []module  `json:"mcpModules"`
	ReadCommands []string  `json:"readCommands"`
	ReservedBins []string  `json:"reservedBins"`
	reads        map[string]bool
	matchers     []matcher
}

func loadCatalog(h *host.Host) func() (catalog, error) {
	return sync.OnceValues(func() (catalog, error) {
		var c catalog
		if err := readJSON(filepath.Join(h.Config.Paths.Code, "agents-cli.json"), &c); err != nil {
			return c, packageUnavailable(err)
		}
		if c.Version <= 0 || c.Commands == nil || c.CLIModules == nil || c.MCPModules == nil {
			return c, packageUnavailable(errors.New("incomplete CLI catalog"))
		}
		c.reads = make(map[string]bool, len(c.ReadCommands))
		for _, id := range c.ReadCommands {
			c.reads[id] = true
		}
		for _, cmd := range c.Commands {
			if !slices.Contains(cmd.Identities, "person") {
				continue
			}
			module, _, _ := strings.Cut(cmd.ID, ":")
			parts := strings.Split(strings.TrimSuffix(apiPath(cmd.Path), "/"), "/")
			statics := 0
			for i, part := range parts {
				if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
					parts[i] = `[^/]+`
				} else {
					parts[i] = regexp.QuoteMeta(part)
					statics++
				}
			}
			c.matchers = append(c.matchers, matcher{cmd.Method, module, regexp.MustCompile("^" + strings.Join(parts, "/") + "/?$"), statics, len(parts), c.reads[cmd.ID]})
		}
		slices.SortStableFunc(c.matchers, func(a, b matcher) int {
			if a.staticSegments != b.staticSegments {
				return b.staticSegments - a.staticSegments
			}
			return b.totalSegments - a.totalSegments
		})
		return c, nil
	})
}

func packageUnavailable(err error) error {
	return apierror.New(apierror.Options{Status: apierror.Unavailable, Reason: "CLI_ARTIFACT_UNAVAILABLE", Domain: "agents", Message: "The CLI metadata is unavailable in this build.", Cause: err})
}
func cliUnauthenticated() error {
	return apierror.New(apierror.Options{Status: apierror.Unauthenticated, Reason: "CLI_UNAUTHENTICATED", Domain: apierror.AppDomain, Message: "Sign in, or present an API key or a run token."})
}
func cliForbidden() error {
	return agentError(apierror.PermissionDenied, "CLI_FORBIDDEN", "This needs agents.cli/use permission.")
}

func hasOnlineToken(r *http.Request) bool {
	return slices.ContainsFunc(r.Header.Values(runTokenHeader), online.IsToken)
}

func (s server) onlineIdentity(r *http.Request, accept bool) (*host.OnlineIdentity, error) {
	if s.h.ResolveOnline != nil {
		identity, err := s.h.ResolveOnline(r, accept)
		if err != nil || identity != nil {
			return identity, err
		}
	}
	return nil, agentError(apierror.Unauthenticated, "ONLINE_AGENT_TOKEN_INVALID", "The OnlineAgent credential is invalid or expired.")
}

// runIdentity resolves an explicitly supplied run token before person or API key authorization.
func (s server) runIdentity(r *http.Request) (string, authorization.Principal, []string, error) {
	if len(r.Header.Values(runTokenHeader)) == 0 {
		return "", authorization.Principal{}, nil, nil
	}
	if hasOnlineToken(r) {
		_, err := s.onlineIdentity(r, false)
		return "", authorization.Principal{}, nil, err
	}
	if s.h.ResolveRun != nil {
		id, actor, actions, err := s.h.ResolveRun(r)
		if err != nil || id != "" {
			return id, actor, actions, err
		}
	}
	return "", authorization.Principal{}, nil, cliUnauthenticated()
}

func (s server) settingsActor(r *http.Request, resource string) (settingsActor, error) {
	runID, actor, actions, err := s.runIdentity(r)
	if err != nil {
		return settingsActor{}, err
	}
	var read, manage bool
	if runID != "" {
		read = slices.Contains(actions, resource+"/read")
		manage = slices.Contains(actions, resource+"/manage")
	} else {
		p, err := s.h.Permissions(r)
		if err != nil {
			return settingsActor{}, err
		}
		actor = p.Principal()
		read = can(p, r, resource, "read")
		manage = can(p, r, resource, "manage")
	}
	if r.Method == http.MethodPatch {
		if !manage {
			return settingsActor{}, forbidden("This needs " + resource + " manage permission.")
		}
	} else if !read {
		return settingsActor{}, forbidden("This needs " + resource + " read permission.")
	}
	return settingsActor{actor.ID, manage}, nil
}

type cliIdentity struct {
	Kind        string   `json:"kind"`
	UserID      string   `json:"userId"`
	DisplayName string   `json:"displayName"`
	RunID       string   `json:"runId,omitempty"`
	Actions     []string `json:"actions"`
	Settings    []string `json:"settings"`
}
type withheldCommand struct {
	ID         string   `json:"id"`
	Summary    string   `json:"summary"`
	Reason     string   `json:"reason"`
	Identities []string `json:"identities"`
	Action     string   `json:"action,omitempty"`
}

func (s server) cliManifest(w http.ResponseWriter, r *http.Request) error {
	id := cliIdentity{Kind: "person", Actions: []string{}, Settings: []string{}}
	allowed := make(map[string]bool)
	var current accessSettings
	var actor authorization.Principal
	if hasOnlineToken(r) {
		identity, err := s.onlineIdentity(r, true)
		if err != nil {
			return err
		}
		actor = identity.Permissions.Principal()
		current, err = s.readSettings(r, "cli")
		if err != nil {
			return err
		}
		allowed[online.AgentsView] = true
		for check := range s.h.Authz.RegisteredActions() {
			key := check.Resource.ID + "/" + check.Action
			if check.Resource.Type == "resource" && key != online.RunSelf && identity.Permissions.Can(r.Context(), check) {
				allowed[key] = true
			}
		}
	} else if len(r.Header.Values(runTokenHeader)) != 0 {
		runID, principal, granted, err := s.runIdentity(r)
		if err != nil {
			return err
		}
		actor = principal
		id.Kind = "run"
		id.RunID = runID
		for _, action := range granted {
			allowed[action] = true
		}
	} else {
		p, err := s.h.Permissions(r)
		if err != nil {
			if recognized := apierror.Recognize(err); recognized != nil && recognized.HTTPStatus() == http.StatusUnauthorized {
				return cliUnauthenticated()
			}
			return err
		}
		actor = p.Principal()
		current, err = s.readSettings(r, "cli")
		if err != nil {
			return err
		}
		if !current.Enabled {
			return cliDisabled()
		}
		if !can(p, r, "agents.cli", "use") {
			return cliForbidden()
		}
		for check, options := range s.h.Authz.RegisteredActions() {
			key := check.Resource.ID + "/" + check.Action
			if check.Resource.Type == "page" || key == online.RunSelf || !p.Can(r.Context(), check) {
				continue
			}
			allowed[key] = true
			if check.Resource.Type == "settings" || slices.ContainsFunc(options.Aliases, func(alias authorization.Check) bool { return alias.Resource.Type == "settings" }) {
				id.Settings = append(id.Settings, key)
			}
		}
	}
	id.UserID = actor.ID
	id.DisplayName = actor.ID
	var name string
	if err := s.h.DB.QueryRowContext(r.Context(), `SELECT COALESCE(NULLIF(name,''),email) FROM "user" WHERE id=?`, actor.ID).Scan(&name); err == nil {
		id.DisplayName = name
	}
	for action := range allowed {
		id.Actions = append(id.Actions, action)
	}
	slices.Sort(id.Actions)
	slices.Sort(id.Settings)
	id.Settings = slices.Compact(id.Settings)
	c, err := s.catalog()
	if err != nil {
		return err
	}
	payload := struct {
		Identity cliIdentity       `json:"identity"`
		Commands []json.RawMessage `json:"commands"`
		Withheld []withheldCommand `json:"withheld"`
	}{id, []json.RawMessage{}, []withheldCommand{}}
	for _, cmd := range c.Commands {
		module, _, _ := strings.Cut(cmd.ID, ":")
		if id.Kind == "person" && (slices.Contains(current.ExcludedModules, module) || current.ReadOnly && !c.reads[cmd.ID]) {
			continue
		}
		reason, action := "", cmd.Action
		if !slices.Contains(cmd.Identities, id.Kind) {
			reason = "identity"
		} else if key := missingAction(cmd, allowed); key != "" {
			reason = "action"
			action = key
		}
		if reason != "" {
			payload.Withheld = append(payload.Withheld, withheldCommand{cmd.ID, cmd.Summary, reason, cmd.Identities, action})
			continue
		}
		raw, err := cmd.forBase(s.base())
		if err != nil {
			return err
		}
		payload.Commands = append(payload.Commands, raw)
	}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tag := credentialHash(string(bytes))[:32]
	w.Header().Set("ETag", `"`+tag+`"`)
	w.Header().Set("Cache-Control", "private, no-cache")
	if strings.Trim(strings.TrimPrefix(r.Header.Get("If-None-Match"), "W/"), `"`) == tag {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	return jsonData(w, http.StatusOK, struct {
		Version  int               `json:"version"`
		ETag     string            `json:"etag"`
		Identity cliIdentity       `json:"identity"`
		Commands []json.RawMessage `json:"commands"`
		Withheld []withheldCommand `json:"withheld"`
	}{c.Version, tag, id, payload.Commands, payload.Withheld})
}

func missingAction(c command, allowed map[string]bool) string {
	if c.Action != "" && !allowed[c.Action] {
		return c.Action
	}
	for _, key := range c.RequiresAll {
		if !allowed[key] {
			return key
		}
	}
	if len(c.RequiresAny) > 0 && !slices.ContainsFunc(c.RequiresAny, func(key string) bool { return allowed[key] }) {
		return strings.Join(c.RequiresAny, " or ")
	}
	return ""
}

// catalogPath decodes within each path segment, like ServeMux. An encoded slash
// inside a route parameter must remain part of that parameter for matching.
func catalogPath(u *url.URL) string {
	if u.RawPath == "" {
		return u.Path
	}
	parts := strings.Split(u.EscapedPath(), "/")
	for i, part := range parts {
		decoded, _ := url.PathUnescape(part)
		parts[i] = strings.ReplaceAll(decoded, "/", "%2F")
	}
	return strings.Join(parts, "/")
}

// ExternalCLI enforces external CLI access settings at the dispatch boundary.
// Mount it around the API handler after removing any public base path.
func ExternalCLI(h *host.Host, next http.Handler) http.Handler {
	s := server{h: h, catalog: loadCatalog(h)}
	return apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		tag := strings.EqualFold(r.Header.Get("X-Nocobase-Client"), "cli")
		credentials := strings.Fields(r.Header.Get("Authorization"))
		if !tag && !(len(credentials) >= 2 && strings.EqualFold(credentials[0], "bearer")) {
			next.ServeHTTP(w, r)
			return nil
		}
		c, err := s.catalog()
		if err != nil {
			return err
		}
		path := catalogPath(r.URL)
		method := r.Method
		if method == http.MethodHead {
			method = http.MethodGet
		}
		for _, entry := range c.matchers {
			if entry.method != method || !entry.pattern.MatchString(path) {
				continue
			}
			isOnline := hasOnlineToken(r)
			if isOnline || slices.ContainsFunc(r.Header.Values(runTokenHeader), func(token string) bool { return strings.HasPrefix(token, "fgr_") }) {
				if isOnline {
					if _, err := s.onlineIdentity(r, true); err != nil {
						return err
					}
				} else if _, _, _, err := s.runIdentity(r); err != nil {
					return err
				}
				// Only the verified execution credential may authenticate this request.
				r = r.Clone(r.Context())
				r.Header.Del("Authorization")
				r.Header.Del("Cookie")
				r.Header.Del(apikeys.Header)
				break
			}
			p, err := h.Permissions(r)
			if err != nil {
				known := apierror.Recognize(err)
				if known == nil || known.Payload("").Reason != "AUTHENTICATION_REQUIRED" {
					return err
				}
			}
			if !tag && p != nil && p.IsCredential() {
				break
			}
			current, err := s.readSettings(r, "cli")
			if err != nil {
				return err
			}
			if !current.Enabled {
				return cliDisabled()
			}
			if slices.Contains(current.ExcludedModules, entry.module) {
				return agentError(apierror.PermissionDenied, "CLI_MODULE_CLOSED", "The module "+entry.module+" is not open to CLI clients.")
			}
			if current.ReadOnly && !entry.readOnly {
				return agentError(apierror.PermissionDenied, "CLI_READ_ONLY", "CLI access is in read-only mode; write commands are blocked.")
			}
			if p != nil && !can(p, r, "agents.cli", "use") {
				return cliForbidden()
			}
			break
		}
		next.ServeHTTP(w, r)
		return nil
	})
}
