package runs

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/agents/skills"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

func invalidToken() error {
	return failure(apierror.Unauthenticated, "RUN_TOKEN_INVALID", "The run token is not valid: the run ended or moved to another runner.")
}
func tokenRun(r *http.Request, h *host.Host) (object, error) {
	values := r.Header.Values("x-nocobase-run-token")
	if len(values) != 1 || !strings.HasPrefix(values[0], "fgr_") {
		return nil, invalidToken()
	}
	row, err := one(r.Context(), h.DB, `SELECT r.* FROM "ag_run_tokens" t JOIN "ag_runs" r ON r."id"=t."run_id" JOIN "ag_runners" n ON n."id"=r."runner_id" WHERE t."token_hash"=? AND t."revoked_at" IS NULL AND t."expires_at">? AND r."runner_id"=t."runner_id" AND r."agent_id"=t."agent_id" AND r."actor_user_id"=t."actor_user_id" AND r."status" IN ('dispatched','running') AND n."status"<>'revoked'`, tokenHash(values[0]), database.UTCDateTime(instant()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidToken()
	}
	if err != nil {
		return nil, err
	}
	_, current, err := commentAuthority(r.Context(), h.DB, h, row)
	if err != nil {
		return nil, err
	}
	if !current {
		return nil, invalidToken()
	}
	return row, nil
}

// ResolveRun resolves only the credential and run-scoped actions available to this run.
func ResolveRun(r *http.Request, h *host.Host) (string, authorization.Principal, []string, error) {
	if !slices.ContainsFunc(r.Header.Values("x-nocobase-run-token"), func(value string) bool { return strings.HasPrefix(value, "fgr_") }) {
		return "", authorization.Principal{}, nil, nil
	}
	row, err := tokenRun(r, h)
	if err != nil {
		return "", authorization.Principal{}, nil, err
	}
	actor := authorization.Principal{Type: authorization.UserPrincipal, ID: text(row["actor_user_id"])}
	actions := []string{"agents.agents/view", "agents.runs/self"}
	if h.Authz == nil {
		return text(row["id"]), actor, actions, nil
	}
	ctx := r.Context()
	agent, err := lookup(ctx, h.DB, `"ag_agents"`, text(row["agent_id"]), "Agent")
	if err != nil {
		return "", authorization.Principal{}, nil, err
	}
	permissions, err := h.Authz.Resolve(ctx, actor)
	if err != nil {
		return "", authorization.Principal{}, nil, err
	}
	follows := text(agent["action_scope"]) == "caller_business"
	granted := strs(agent["actions"])
	for check, options := range h.Authz.RegisteredActions() {
		if check.Resource.Type != "resource" || !options.CredentialAllowed || options.HumanOnly {
			continue
		}
		key := check.Resource.ID + "/" + check.Action
		if follows {
			if !options.FollowsCaller(check) {
				continue
			}
		} else if !slices.Contains(granted, key) {
			continue
		}
		if row["parent_run_id"] != nil && !readingAction(check) {
			continue
		}
		if !slices.Contains(actions, key) && permissions.Can(ctx, check) {
			actions = append(actions, key)
		}
	}
	slices.Sort(actions)
	return text(row["id"]), actor, actions, nil
}

func readingAction(check authorization.Check) bool {
	action := check.Action
	return action == "view" || action == "read" || strings.HasPrefix(action, "read-")
}

func registerCredentials(mux *http.ServeMux, h *host.Host, redactions *reportRedactions) {
	const current = "/api/agents/runs/current"
	serve(mux, "GET "+current, currentRun(h, "self"))
	serve(mux, "GET "+current+"/context", currentRun(h, "context"))
	serve(mux, "PATCH "+current+"/conversation", currentRun(h, "title"))
	serve(mux, "POST "+current+"/conversation/askOwner", currentRun(h, "askOwner"))
	const leased = "/api/agents/runners/runs/{runId}/"
	serve(mux, "GET "+leased+"skills/{slug}", leasedRun(h, redactions, "skills"))
	mount := leasedRun(h, redactions, "mounts")
	mux.HandleFunc("GET "+leased+"mounts/{name}", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "private, no-store")
		bundle, _, err := mount(r)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(object{"data": bundle})
	}))
	serve(mux, "POST "+leased+"gitCredentials", leasedRun(h, redactions, "gitCredentials"))
	serve(mux, "POST "+leased+"npmCredentials", leasedRun(h, redactions, "npmCredentials"))
}

func currentRun(h *host.Host, action string) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		run, err := tokenRun(r, h)
		if err != nil {
			return nil, nil, err
		}
		id := text(run["id"])
		switch action {
		case "self":
			agent, err := lookup(ctx, h.DB, `"ag_agents"`, text(run["agent_id"]), "Agent")
			if err != nil {
				return nil, nil, err
			}
			batch, _, err := pendingFor(ctx, h.DB, h, run, agent, nil)
			pending := batch.kept
			if err != nil {
				return nil, nil, err
			}
			return object{"runId": id, "agent": object{"id": agent["id"], "name": agent["name"]}, "attempt": number(run["attempt"]), "freshSession": truth(run["fresh_session"]), "status": run["status"], "subjectRef": subjectRef(run), "actorUserId": run["actor_user_id"], "inputs": pending, "cancelRequested": run["cancel_requested_at"] != nil}, nil, nil
		case "context":
			if kind := text(run["subject_kind"]); kind != "conversation" {
				binding := subjectBinding(h, kind)
				if binding.Assemble == nil {
					return nil, nil, missing("Run context")
				}
				data, err := currentSubjectData(ctx, h, run, binding)
				return result(data, err)
			}
			_, data, err := subjectContext(ctx, h.DB, run)
			if err == nil && obj(data["conversation"]) == nil {
				err = missing("Run context")
			}
			delete(data, "projectId")
			return result(data, err)
		}
		if text(run["subject_kind"]) != "conversation" {
			return nil, nil, missing("Conversation")
		}
		var body object
		if err = readBody(r, &body); err != nil {
			return nil, nil, err
		}
		value, limit := text(body["title"]), 40
		if action == "askOwner" {
			value, limit = text(body["question"]), 500
		}
		value = strings.TrimSpace(value)
		if value == "" || utf8.RuneCountInString(value) > limit {
			return nil, nil, invalid("The requested text is empty or too long.")
		}
		conversationID := text(run["subject_id"])
		out, err := mutate(ctx, h.DB, func(tx *sql.Tx) (object, error) {
			if err := lock(ctx, tx, `"ag_conversations"`, conversationID); err != nil {
				return nil, err
			}
			row, err := lookup(ctx, tx, `"ag_conversations"`, conversationID, "Conversation")
			if err != nil {
				return nil, err
			}
			if text(row["user_id"]) != text(run["actor_user_id"]) {
				return nil, missing("Conversation")
			}
			if action == "title" {
				if text(row["title_source"]) == "user" {
					return nil, failure(apierror.FailedPrecondition, "CONVERSATION_CONFLICT", "The person renamed this conversation; keep their title.")
				}
				_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "title"=?,"title_source"='agent',"updated_at"=? WHERE "id"=?`, value, database.UTCDateTime(instant()), conversationID)
				row["title"] = value
			} else {
				issue := strings.TrimSpace(text(body["issue"]))
				if utf8.RuneCountInString(issue) > 255 {
					return nil, invalid("The issue is too long.")
				}
				meta := obj(row["metadata"])
				if meta == nil {
					meta = object{}
				}
				meta["ownerQuestion"] = nil
				if issue != "" {
					meta["ownerQuestion"] = object{"issue": issue, "askedAt": instant()}
				}
				_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "needs_you"='confirm',"needs_you_seq"="last_seq","needs_you_text"=?,"metadata"=?,"updated_at"=? WHERE "id"=?`, value, jsonValue(meta), database.UTCDateTime(instant()), conversationID)
			}
			return fields(row, "id title"), err
		})
		if err != nil {
			return nil, nil, err
		}
		if h.OnRunChanged != nil {
			if err = h.OnRunChanged(ctx, h, id); err != nil {
				return nil, nil, err
			}
		}
		if action == "askOwner" {
			return out, object{"message": "The owner is asked; end your turn, and their answer reaches you as a new message."}, nil
		}
		return out, nil, nil
	}
}

// Deployment settings select an exact subject and actor. The files in a mount are
// captured at dispatch so a live attempt sees the same bundle throughout its lease.
type configuredWorkspace struct {
	AllowedScopes []host.SubjectScope `json:"allowedScopes"`
	Dirs          []host.SubjectDir   `json:"dirs"`
	subjectScopes []host.SubjectScope
	pin           string
	directoryKey  *string
	scopes        []string
	ActorUserIDs  []string          `json:"actorUserIds"`
	ReadOnly      bool              `json:"readOnly,omitempty"`
	Repos         []host.Repository `json:"repos"`
	Mounts        []configuredMount `json:"mounts"`
}

func (w *configuredWorkspace) initDirs() error {
	if len(w.Dirs) == 0 {
		for i := range w.Repos {
			w.Repos[i].Kind = "repo"
			w.Dirs = append(w.Dirs, host.SubjectDir{Repository: w.Repos[i]})
		}
		return nil
	}
	if len(w.Repos) > 0 {
		return errors.New("configure either dirs or repos, not both")
	}
	var paths []string
	for _, dir := range w.Dirs {
		if dir.ScopeID != "" && !slices.Contains(w.scopes, dir.ScopeID) {
			w.scopes = append(w.scopes, dir.ScopeID)
		}
		switch dir.Kind {
		case "repo":
			if dir.RunnerID != "" {
				return errors.New("runner pin requires a local directory")
			}
			w.Repos = append(w.Repos, dir.Repository)
		case "directory":
			if dir.RunnerID == "" || w.pin != "" && dir.RunnerID != w.pin || dir.URL != "" || dir.Branch != "" || dir.DefaultBranch != "" || dir.Initial || dir.InitializeIfEmpty || strings.ContainsAny(dir.Path, "\x00\r\n") || !absoluteDir.MatchString(dir.Path) || !agentprotocol.WithinUnits(dir.Path, 1024) || !agentprotocol.WithinUnits(dir.Name, 255) || !agentprotocol.WithinUnits(dir.InitPrompt, 10000) {
				return errors.New("invalid configured runner directory")
			}
			w.pin = dir.RunnerID
			key := dir.RunnerID + ":" + dir.Path
			if slices.Contains(paths, key) {
				return errors.New("duplicate configured runner directory")
			}
			paths = append(paths, key)
		default:
			return errors.New("invalid workspace directory type")
		}
	}
	if len(paths) > 0 {
		key := strings.Join(paths, "\n")
		w.directoryKey = &key
		if !agentprotocol.WithinUnits(key, 1100) {
			return errors.New("runner directory key too long")
		}
	}
	return nil
}

var absoluteDir = regexp.MustCompile(`^(?:/|[A-Za-z]:[\\/])`)

func (w *configuredWorkspace) payloadDirs() []any {
	dirs := make([]any, 0, len(w.Dirs))
	for _, dir := range w.Dirs {
		if dir.Kind == "repo" {
			dirs = append(dirs, dir.Repository)
			continue
		}
		local := object{"kind": "directory", "path": dir.Path}
		if dir.Name != "" {
			local["name"] = dir.Name
		}
		if dir.InitPrompt != "" {
			local["initPrompt"] = dir.InitPrompt
		}
		dirs = append(dirs, local)
	}
	return dirs
}

type configuredMount struct {
	Name   string `json:"name"`
	Hash   string `json:"hash,omitempty"`
	Target string `json:"target"`
	Note   string `json:"note,omitempty"`
	Files  []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"files"`
}

var mountNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var configuredGitSCP = regexp.MustCompile(`^([A-Za-z0-9_.-]+@)?[A-Za-z0-9][A-Za-z0-9.-]*:[A-Za-z0-9_./-]+$`)
var configuredGitBranch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,254}$`)

func validConfiguredRepoURL(raw string) bool {
	if raw == "" || len(raw) > 2000 || strings.ContainsAny(raw, "\x00\r\n") {
		return false
	}
	if filepath.IsAbs(raw) || configuredGitSCP.MatchString(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return false
	}
	if u.Scheme == "file" {
		return u.User == nil && u.Host == "" && filepath.IsAbs(u.Path)
	}
	if u.Hostname() == "" {
		return false
	}
	switch u.Scheme {
	case "http", "https":
		return u.User == nil
	case "ssh":
		if u.User == nil {
			return true
		}
		_, password := u.User.Password()
		return !password
	}
	return false
}

func validConfiguredBranch(ref string) bool {
	if !configuredGitBranch.MatchString(ref) || strings.Contains(ref, "..") || strings.HasPrefix(ref, "refs/") || strings.HasSuffix(ref, ".") {
		return false
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func workspaceRelative(path string) bool {
	if !fs.ValidPath(path) || path == "." || len(path) > 1024 || strings.ContainsAny(path, "\\:\x00") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func configuredRunWorkspace(h *host.Host, row object) (*configuredWorkspace, error) {
	if h == nil {
		return nil, nil
	}
	all := obj(h.Config.Setting("agents.runWorkspaces").Value)
	raw := obj(all[text(row["subject_kind"])])[text(row["subject_id"])]
	if raw == nil {
		return nil, nil
	}
	payload, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var workspace configuredWorkspace
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&workspace); err != nil {
		return nil, errors.New("invalid configured runner workspace")
	}
	if !slices.Contains(workspace.ActorUserIDs, text(row["actor_user_id"])) {
		return nil, nil
	}
	return validateWorkspace(&workspace)
}

func validateWorkspace(workspace *configuredWorkspace) (*configuredWorkspace, error) {
	if len(workspace.Repos) > 30 || len(workspace.Dirs) > 30 || len(workspace.Mounts) > 40 {
		return nil, errors.New("configured runner workspace has too many entries")
	}
	if err := workspace.initDirs(); err != nil {
		return nil, err
	}
	paths := []string{}
	reserve := func(path string) bool {
		if !workspaceRelative(path) {
			return false
		}
		for _, existing := range paths {
			if existing == path || strings.HasPrefix(existing, path+"/") || strings.HasPrefix(path, existing+"/") {
				return false
			}
		}
		paths = append(paths, path)
		return true
	}
	for i := range workspace.Repos {
		repo := &workspace.Repos[i]
		if !reserve(repo.Path) || !validConfiguredRepoURL(repo.URL) || !validConfiguredBranch(repo.Branch) || !validConfiguredBranch(repo.DefaultBranch) || repo.Branch == repo.DefaultBranch && !repo.Initial || len(repo.Name) > 255 || len(repo.InitPrompt) > 10000 {
			return nil, errors.New("invalid configured runner repository")
		}
	}
	seen := map[string]bool{}
	var total int
	for i := range workspace.Mounts {
		mount := &workspace.Mounts[i]
		if !mountNamePattern.MatchString(mount.Name) || seen[mount.Name] || !reserve(mount.Target) || len(mount.Target) > 255 || len(mount.Note) > 2000 || len(mount.Files) > 2000 {
			return nil, errors.New("invalid configured runner mount")
		}
		seen[mount.Name] = true
		files := map[string]bool{}
		for _, file := range mount.Files {
			if !workspaceRelative(file.Path) || files[file.Path] {
				return nil, errors.New("invalid configured runner mount file")
			}
			files[file.Path] = true
			total += len(file.Content)
			if total > 4<<20 {
				return nil, errors.New("configured runner mounts exceed four MiB")
			}
		}
		serialized, err := json.Marshal(mount.Files)
		if err != nil {
			return nil, err
		}
		mount.Hash = fmt.Sprintf("%x", sha256.Sum256(serialized))
	}
	return workspace, nil
}

func (w *configuredWorkspace) offers(runID string) []object {
	result := make([]object, 0, len(w.Mounts))
	for _, mount := range w.Mounts {
		offer := object{"name": mount.Name, "hash": mount.Hash, "target": mount.Target, "bundleUrl": "/api/agents/runners/runs/" + url.PathEscape(runID) + "/mounts/" + url.PathEscape(mount.Name)}
		if mount.Note != "" {
			offer["note"] = mount.Note
		}
		result = append(result, offer)
	}
	return result
}

func leasedRun(h *host.Host, redactions *reportRedactions, action string) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		runnerID, err := runners.Authenticate(ctx, h, r, "")
		if err != nil {
			return nil, nil, err
		}
		id := r.PathValue("runId")
		row, err := heldAttempt(ctx, h, id, runnerID)
		if err != nil {
			return nil, nil, err
		}
		switch action {
		case "skills":
			history := array(row["execution_history"])
			if len(history) == 0 {
				return nil, nil, missing("Skill")
			}
			offered, _ := obj(history[len(history)-1])["skills"].([]any)
			for _, value := range offered {
				skill := obj(value)
				if text(skill["slug"]) == r.PathValue("slug") {
					return result(skills.Bundle(ctx, h, skills.RunSkill{Slug: text(skill["slug"]), Version: text(skill["version"]), Hash: text(skill["hash"])}))
				}
			}
			return nil, nil, missing("Skill")
		case "mounts":
			name := r.PathValue("name")
			if !mountNamePattern.MatchString(name) {
				return nil, nil, invalid("Invalid mount name.")
			}
			history := array(row["execution_history"])
			if len(history) > 0 {
				latest := obj(history[len(history)-1])
				if number(latest["attempt"]) == number(row["attempt"]) && text(latest["runnerId"]) == runnerID {
					offered, _ := latest["mountBundles"].([]any)
					for _, value := range offered {
						mount := obj(value)
						if text(mount["name"]) == name {
							return object{"name": name, "hash": mount["hash"], "files": mount["files"]}, nil, nil
						}
					}
				}
			}
			return nil, nil, missing("Mount")
		}
		var body object
		if err = readBody(r, &body); err != nil {
			return nil, nil, err
		}
		return result(redactions.issue(r, h, row, body, runnerID, action))
	}
}
