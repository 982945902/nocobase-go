package runs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"nocobase.local/server/internal/database"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/agents/skills"
	"nocobase.local/server/internal/agents/variables"
	"nocobase.local/server/internal/realtime"
)

type claimRequest struct {
	Free  *int           `json:"free"`
	Tools map[string]int `json:"tools"`
}

func appIdentity(h *host.Host) object {
	name := first(text(h.Config.Setting("agents.app.id").Value), text(h.Config.Setting("agents.cli.name").Value), h.Config.App.Name, "nocobase")
	return object{"id": name, "name": first(text(h.Config.Setting("agents.app.name").Value), name)}
}

func runnerCLI(h *host.Host, app object) string {
	return first(h.RunnerCLI, text(h.Config.Setting("agents.cli.name").Value), text(app["id"]))
}

func tokenHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
func (s *claimScan) locked(ctx context.Context, h *host.Host, runnerID string, request claimRequest, selected object, access *preparedAccess) (object, error) {
	var boundID, boundOwner string
	result, err := mutate(ctx, h.DB, func(tx *sql.Tx) (object, error) {
		output := object{"runs": []object{}}
		if *request.Free == 0 {
			return output, nil
		}
		if err := lockWork(ctx, tx, `"ag_runners"`, runnerID); err != nil {
			return nil, err
		}
		runner, err := lookup(ctx, tx, `"ag_runners"`, runnerID, "Runner")
		if err != nil {
			return nil, err
		}
		if text(runner["status"]) != "online" || runnerLowOnDisk(runner) || !runners.SupportsProtocol(number(runner["protocol_version"])) {
			return output, nil
		}
		free, toolUse, err := runnerCapacity(ctx, tx, runner)
		if err != nil {
			return nil, err
		}
		free = min(free, *request.Free)
		if free <= 0 {
			s.full = true
			return output, nil
		}
		now := time.Now().UTC()
		at := timestamp(now)
		if selected == nil && truth(runner["accept_jobs"]) {
			jobs, err := claimJobs(ctx, tx, h, runner, free, now)
			if err != nil {
				return nil, err
			}
			if len(jobs) > 0 {
				output["jobs"] = jobs
				return output, nil
			}
		}
		if runnerDraining(runner) {
			return output, nil
		}
		var candidates []object
		if selected != nil {
			candidates = []object{selected}
		} else if !database.IsPostgres(h.DB) {
			order := `r."priority",r."created_at",r."id"`
			actorFilter := ""
			args := []any{database.UTCDateTime(at), runnerID}
			if runner["trust"] != "team" && len(h.Subjects) == 0 {
				actorFilter = ` AND r."actor_user_id"=?`
				args = append(args, runner["owner_user_id"])
			}
			candidates, err = query(ctx, tx, `SELECT r."id",r."agent_id",r."comment_root_run_id" FROM "ag_runs" r JOIN "ag_agents" a ON a."id"=r."agent_id" WHERE r."status"='queued' AND r."agent_type"<>'online' AND (r."available_at" IS NULL OR r."available_at"<=?) AND (r."runner_pin_id" IS NULL OR r."runner_pin_id"=?)`+actorFilter+` AND a."archived_at" IS NULL AND a."deleted_at" IS NULL AND a."status"='enabled' ORDER BY `+order, args...)
			if err != nil {
				return nil, err
			}
		}
		for _, candidate := range candidates {
			agentID, id := text(candidate["agent_id"]), text(candidate["id"])
			if err = lockWork(ctx, tx, `"ag_agents"`, agentID); err != nil {
				return nil, err
			}
			if rootID := text(candidate["comment_root_run_id"]); rootID != "" && rootID != id {
				if err := lockWork(ctx, tx, `"ag_runs"`, rootID); err != nil {
					return nil, err
				}
			}
			if err = lockWork(ctx, tx, `"ag_runs"`, id); err != nil {
				return nil, err
			}
			run, err := lookup(ctx, tx, `"ag_runs"`, id, "Run")
			if err != nil {
				return nil, err
			}
			if text(run["status"]) != "queued" || text(run["available_at"]) > at || run["cancel_requested_at"] != nil || run["runner_pin_id"] != nil && run["runner_pin_id"] != runnerID || run["agent_id"] != agentID || run["comment_root_run_id"] != candidate["comment_root_run_id"] {
				continue
			}
			run, err = refreshQueuedIdentity(ctx, tx, h, run, now)
			if err != nil {
				return nil, err
			}
			if run == nil || runner["trust"] != "team" && runner["owner_user_id"] != run["actor_user_id"] {
				continue
			}
			if access != nil && (number(run["revision"]) != access.revision || run["actor_user_id"] != access.request.Run["actorUserId"] || number(run["attempt"]) != number(access.request.Run["attempt"])) {
				continue
			}
			if run["execution_history"] != nil {
				reserved, err := upgradeReservation(ctx, tx, run, runnerID, now)
				if err != nil {
					return nil, err
				}
				if reserved {
					continue
				}
			}
			agent, err := lookup(ctx, tx, `"ag_agents"`, agentID, "Agent")
			if err != nil {
				return nil, err
			}
			if text(agent["status"]) != "enabled" || agent["archived_at"] != nil || agent["deleted_at"] != nil || !runnerAllowsAgent(runner, agent) {
				continue
			}
			if run["comment_root_run_id"] != nil {
				allowed, err := commentEligibility(ctx, tx, h, run, agent, now, runner["trust"] == "team")
				if err != nil {
					return nil, err
				}
				if !allowed {
					continue
				}
			}
			count, err := one(ctx, tx, `SELECT COUNT(*) AS "total" FROM "ag_runs" WHERE "agent_id"=? AND "status" IN ('dispatched','running')`, agentID)
			if err != nil {
				return nil, err
			}
			if number(count["total"]) >= max(1, number(agent["max_concurrent_runs"])) {
				continue
			}
			current, err := one(ctx, tx, `SELECT COUNT(*) AS "total" FROM "ag_runs" WHERE "status" IN ('dispatched','running') AND "subject_kind"=? AND "subject_id"=? AND "thread_scope"=?`, run["subject_kind"], run["subject_id"], run["thread_scope"])
			if err != nil {
				return nil, err
			}
			if number(current["total"]) > 0 {
				continue
			}
			entry := chooseTool(runner, agent, run, request.Tools, toolUse, now)
			if entry == nil {
				continue
			}
			requires := strs(run["requires"])
			if !covers(runner, requires) {
				continue
			}
			bind := false
			if run["subject_kind"] == "conversation" {
				var assigned sql.NullString
				stmt := `SELECT "runner_id" FROM "ag_conversations" WHERE "id"=? AND "user_id"=?`
				if database.IsPostgres(h.DB) {
					stmt += ` FOR UPDATE`
				}
				err := tx.QueryRowContext(ctx, stmt, run["subject_id"], run["actor_user_id"]).Scan(&assigned)
				if errors.Is(err, sql.ErrNoRows) || err == nil && assigned.Valid && assigned.String != runnerID {
					continue
				}
				if err != nil {
					return nil, err
				}
				bind = !assigned.Valid
			}
			if subjectBinding(h, text(run["subject_kind"])).ActsAs != nil {
				refreshed, err := refreshQueuedIdentity(ctx, tx, h, run, now)
				if err != nil {
					return nil, err
				}
				if refreshed == nil || refreshed["actor_user_id"] != run["actor_user_id"] {
					continue
				}
			}
			payload, err := prepareRun(ctx, tx, h, runner, agent, run, entry, requires, now, access)
			if err != nil {
				return nil, err
			}
			if payload != nil {
				if root := text(run["comment_root_run_id"]); root != "" && runner["trust"] == "team" {
					if err := withdrawCommentRequests(ctx, tx, root, id, now); err != nil {
						return nil, err
					}
				}
				if bind {
					boundID, boundOwner = text(run["subject_id"]), text(run["actor_user_id"])
					if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "runner_id"=? WHERE "id"=? AND "runner_id" IS NULL`, runnerID, boundID); err != nil {
						return nil, err
					}
				}
				output["runs"] = []object{payload}
				return output, nil
			}
		}
		return output, nil
	})
	if err == nil && boundID != "" && h.Sockets != nil {
		_, _ = h.Sockets.Publish(ctx, "agents:conversations", object{"kind": "conversation.changed", "conversationId": boundID}, realtime.PublishOptions{UserID: boundOwner})
	}
	return result, err
}

// RunnerFits reports whether an online runner is eligible for an agent's normal
// tool selection. Callers check actor visibility and live capacity separately.
func RunnerFits(agent, runner map[string]any) bool {
	return runnerFitsRun(agent, runner, nil, time.Now())
}

func runnerFitsRun(agent, runner, run object, now time.Time) bool {
	return text(runner["status"]) == "online" &&
		!runnerDraining(runner) && !runnerLowOnDisk(runner) &&
		runnerAllowsAgent(runner, agent) &&
		chooseTool(runner, agent, run, nil, nil, now) != nil
}

func runnerDraining(runner object) bool {
	draining := obj(runner["load"])["draining"]
	return draining == "updatePending" || draining == "pruning" || draining == "diskLow" || truth(draining) || truth(obj(runner["policy"])["draining"])
}

func runnerLowOnDisk(runner object) bool {
	disk := obj(obj(runner["workspace_usage"])["disk"])
	return disk["freeBytes"] != nil && number(disk["freeBytes"]) < number(disk["minFreeBytes"])
}
func covers(runner object, requires []string) bool {
	features := array(runner["features"])
	for _, required := range requires {
		if !has(features, required) {
			return false
		}
	}
	return true
}
func runnerAllowsAgent(runner, agent object) bool {
	ids := array(agent["runner_ids"])
	if len(ids) > 0 && !has(ids, text(runner["id"])) {
		return false
	}
	policy := obj(runner["policy"])
	if !runners.PolicyMatches(policy["agents"], text(agent["id"]), text(agent["name"])) {
		return false
	}
	allowed := strs(policy["agentIds"])
	if len(allowed) > 0 && !slices.Contains(allowed, text(agent["id"])) {
		return false
	}
	return !slices.Contains(strs(policy["deniedAgentIds"]), text(agent["id"]))
}
func chooseTool(runner, agent, run object, reported map[string]int, used map[string]int, now time.Time) object {
	entries := array(agent["model_entries"])
	if len(entries) == 0 && text(agent["tool"]) != "" {
		entries = []any{object{"tool": agent["tool"], "model": agent["model"], "effort": agent["effort"]}}
	}
	var pinned object
	if run["runner_pin_id"] != nil && !truth(run["fresh_session"]) {
		pinned = run
		if history := array(run["execution_history"]); len(history) > 0 {
			pinned = obj(history[len(history)-1])
		}
	}
	report := runners.ToolReport{Tools: array(runner["tools"]), Unavailable: array(runner["unavailable_models"]), Limits: obj(runner["quota_limits"])}
	if runner["enabled_tools"] != nil {
		report.Enabled = strs(runner["enabled_tools"])
	}
	if len(report.Limits) > 0 {
		report.Usage = array(runner["quota_usage"])
	}
	limits := obj(runner["tool_slots"])
	for _, candidate := range entries {
		entry := obj(candidate)
		tool, model := text(entry["tool"]), text(entry["model"])
		if text(pinned["tool"]) != "" && (tool != pinned["tool"] || model != text(pinned["model"])) {
			continue
		}
		if room, ok := reported[tool]; ok && room <= 0 {
			continue
		}
		if limit, ok := limits[tool]; ok && used[tool] >= number(limit) {
			continue
		}
		if installed := report.Match(tool, model, now); installed != nil {
			return object{"kind": tool, "model": nullable(model), "effort": nullable(text(entry["effort"])), "version": installed["version"]}
		}
	}
	return nil
}

var baseToolPolicy = object{
	"permissionMode": "acceptEdits", "idleTimeoutMs": 1800000,
	"allowedCommands": []string{`^(cd|git|ls|cat|head|tail|grep|rg|find|wc|diff|sed|awk|sort|uniq|echo|printf|pwd|which|mkdir|touch|cp|mv)\b`, `^(node|npm|npx|pnpm|yarn|tsc|vitest|jest|eslint|prettier|python3?|pip3?|pytest|go|cargo|make)\b`},
	"deniedPatterns":  []string{`\brm\s+-[a-z]*r[a-z]*f?\s+/(\s|$)`, `\bsudo\b`, `\bcurl\b[^|]*\|\s*(sh|bash|zsh)\b`, `\bgit\s+push\b[^\n]*--force\b`, `\bchmod\s+-R\s+777\b`},
}

func (w *configuredWorkspace) variableTargets(agentID, project string) []variables.Target {
	targets := []variables.Target{{Scope: "team"}}
	if project != "" {
		targets = append(targets, variables.Target{Scope: "project", ScopeID: project})
	}
	if w != nil {
		for _, s := range w.subjectScopes {
			targets = append(targets, variables.Target{Scope: s.Scope, ScopeID: s.ScopeID})
		}
		for _, id := range w.scopes {
			targets = append(targets, variables.Target{Scope: "workdir", ScopeID: id})
		}
	}
	return append(targets, variables.Target{Scope: "agent", ScopeID: agentID})
}

func fitsWorkspace(runner, subject object, configured *configuredWorkspace) bool {
	policy := obj(runner["policy"])
	if !runners.PolicyMatches(policy["subjects"], text(subject["key"])) {
		return false
	}
	if configured == nil {
		return true
	}
	if len(configured.Mounts) > 0 && !covers(runner, []string{"mounts"}) || len(configured.Repos) > 0 && !covers(runner, []string{"checkout"}) {
		return false
	}
	if configured.pin != "" && (runner["id"] != configured.pin || !covers(runner, []string{"directories"})) {
		return false
	}
	for _, repo := range configured.Repos {
		if !runners.PolicyAllowsRepo(policy["repos"], repo.URL) {
			return false
		}
	}
	return true
}

func subjectContext(ctx context.Context, c connection, run object) (object, object, error) {
	kind, id := text(run["subject_kind"]), text(run["subject_id"])
	subject := object{"key": kind + ":" + id}
	data := object{"subject": object{"kind": kind, "id": id}}
	if kind != "conversation" {
		return subject, data, nil
	}
	conversation, err := one(ctx, c, `SELECT "id","title","user_id","project_id","source","created_at","metadata",(SELECT "name" FROM "user" WHERE "id"="ag_conversations"."user_id") AS "owner_name" FROM "ag_conversations" WHERE "id"=? AND "user_id"=?`, id, run["actor_user_id"])
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	subject["key"] = "chat-" + id
	subject["url"] = "/?chat=" + url.QueryEscape(id)
	if title := text(conversation["title"]); title != "" {
		subject["title"] = title
	}
	return subject, object{"projectId": conversation["project_id"], "conversation": conversation}, nil
}

func upgradeRunner(run object, now time.Time) string {
	history := array(run["execution_history"])
	if len(history) == 0 {
		return ""
	}
	last := obj(history[len(history)-1])
	if last["failureReason"] != "runnerUpgrade" {
		return ""
	}
	finished, err := time.Parse(time.RFC3339Nano, text(last["finishedAt"]))
	if err != nil || !now.Before(finished.Add(5*time.Minute)) {
		return ""
	}
	return text(last["runnerId"])
}

func upgradeReservation(ctx context.Context, c connection, run object, claimant string, now time.Time) (bool, error) {
	reserved := upgradeRunner(run, now)
	if reserved == "" || reserved == claimant {
		return false, nil
	}
	previous, err := one(ctx, c, `SELECT "status" FROM "ag_runners" WHERE "id"=?`, reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return previous["status"] != "revoked", err
}

var errClaimChanged = errors.New("the candidate no longer matches this claim")

func prepareRun(ctx context.Context, tx *sql.Tx, h *host.Host, runner, agent, run, entry object, requires []string, now time.Time, access *preparedAccess) (object, error) {
	if !database.IsPostgres(h.DB) {
		return assembleRun(ctx, tx, h, runner, agent, run, entry, requires, now, access)
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT run_assembly"); err != nil {
		return nil, err
	}
	payload, err := assembleRun(ctx, tx, h, runner, agent, run, entry, requires, now, access)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var pg interface{ SQLState() string }
		if errors.As(err, &pg) && !strings.HasPrefix(pg.SQLState(), "22") && !strings.HasPrefix(pg.SQLState(), "23") {
			return nil, err
		}
		if _, rollbackErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT run_assembly"); rollbackErr != nil {
			return nil, rollbackErr
		}
	}
	if _, releaseErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT run_assembly"); releaseErr != nil {
		return nil, releaseErr
	}
	if err == nil || errors.Is(err, errClaimChanged) {
		return payload, nil
	}
	var failure *host.RepoAccessError
	if errors.As(err, &failure) {
		return nil, repoFailure(ctx, tx, run, failure, now)
	}
	const detail = "The run could not be prepared."
	if number(run["claim_failures"])+1 >= 3 {
		_, err = runWork.finish(ctx, tx, run, "failed", "setupFailed", detail, now, false)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE ag_runs SET claim_failures=claim_failures+1,failure_reason='setupFailed',failure_detail=?,failure_params=?,updated_at=?,revision=revision+1 WHERE id=?`, detail, repoBudget(run), database.UTCDateTime(timestamp(now)), run["id"])
	}
	return nil, err
}

func assembleRun(ctx context.Context, tx *sql.Tx, h *host.Host, runner, agent, run, entry object, requires []string, now time.Time, access *preparedAccess) (object, error) {
	id, agentID, runnerID := text(run["id"]), text(agent["id"]), text(runner["id"])
	at, lease := timestamp(now), timestamp(now.Add(startTimeout))
	batch, err := claimInputs(ctx, tx, h, run, agent, runner, now)
	if err != nil || batch == nil {
		return nil, err
	}
	subject, assembly, err := subjectContext(ctx, tx, run)
	if err != nil {
		return nil, err
	}
	if assembly == nil {
		return nil, nil
	}
	app := appIdentity(h)
	name := runnerCLI(h, app)
	pending := batch.kept
	draft, err := assembleSubject(ctx, tx, h, run, runner, agent, subject, assembly, pending, name, text(app["name"]))
	if err != nil {
		return nil, err
	}
	configured, err := subjectWorkspace(h, run, draft.spec)
	if err != nil {
		return nil, err
	}
	if draft.spec.Key != "" {
		subject["key"] = draft.spec.Key
	}
	if !fitsWorkspace(runner, subject, configured) {
		return nil, errClaimChanged
	}
	if draft.spec.WorkspaceKey != "" {
		if !covers(runner, []string{"workspaceKey"}) {
			return nil, errClaimChanged
		}
		if !slices.Contains(requires, "workspaceKey") {
			requires = append(requires, "workspaceKey")
		}
	}
	if override := draft.spec.Effort; override != nil {
		entry["effort"], err = roster.RunnerEffort(array(runner["tools"]), text(entry["kind"]), text(entry["model"]), *override)
		if err != nil {
			return nil, err
		}
	}
	if configured != nil {
		// A personal runner may be owned by someone other than the actor who can see this workspace.
		if text(runner["trust"]) != "team" && text(runner["owner_user_id"]) != text(run["actor_user_id"]) {
			return nil, nil
		}
		if len(configured.Repos) > 0 && !slices.Contains(requires, "checkout") {
			requires = append(requires, "checkout")
		}
		if configured.pin != "" && !slices.Contains(requires, "directories") {
			requires = append(requires, "directories")
		}
		if len(configured.Mounts) > 0 && !slices.Contains(requires, "mounts") {
			requires = append(requires, "mounts")
		}
	}
	project := text(assembly["projectId"])
	variableTargets := configured.variableTargets(agentID, project)
	skillTargets := []skills.Target{{Scope: "global", ScopeID: "default"}}
	for _, target := range variableTargets {
		if (target.Scope != "team" || target.ScopeID != "") && target.Scope != "agent" {
			skillTargets = append(skillTargets, skills.Target(target))
		}
	}
	var directoryKey *string
	if configured != nil {
		directoryKey = configured.directoryKey
	}
	service := variables.NewService(h.DB, h.Config.SecretKeys, h.GenerateID)
	prepared, err := service.PrepareRun(ctx, tx, variableTargets)
	if err != nil {
		return nil, err
	}
	installedSkills, err := skills.ForRun(ctx, tx, skillTargets, id)
	if err != nil {
		return nil, err
	}
	if len(installedSkills) > 0 && !slices.Contains(requires, "skills") {
		requires = append(requires, "skills")
	}
	if len(prepared.Names) > 0 && !slices.Contains(requires, "secrets") {
		requires = append(requires, "secrets")
	}
	if !covers(runner, requires) || (len(prepared.TeamOnly) > 0 && text(runner["trust"]) != "team") {
		return nil, nil
	}
	var selection object
	if isFallback(h, run, agent, entry) {
		needs := placementNeeds{skills: len(installedSkills) > 0, secrets: len(prepared.Names) > 0, team: len(prepared.TeamOnly) > 0, variables: prepared.Passthrough}
		var wait bool
		selection, wait, err = modelAdmission(ctx, tx, h, run, agent, needs, batch.kept, now)
		if err != nil {
			return nil, err
		}
		if wait {
			return nil, errClaimChanged
		}
	}
	env, err := prepared.Deliver(ctx, id, runnerID)
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = []variables.Value{}
	}
	if installedSkills == nil {
		installedSkills = []skills.RunSkill{}
	}
	clean, err := consumeWorkspaceResets(ctx, tx, text(run["subject_kind"]), text(run["subject_id"]), id, at)
	if err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	expires := timestamp(now.Add(7 * 24 * time.Hour))
	tokenID, err := runIDGenerator(h.GenerateID)()
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_tokens"("id","token_hash","run_id","runner_id","agent_id","actor_user_id","expires_at","created_at") VALUES(?,?,?,?,?,?,?,?)`, tokenID, tokenHash(token), id, runnerID, agentID, run["actor_user_id"], database.UTCDateTime(expires), database.UTCDateTime(at)); err != nil {
		return nil, err
	}
	if err := batch.settle(ctx, tx, run, at, true); err != nil {
		return nil, err
	}
	seq, err := one(ctx, tx, `SELECT COALESCE(MAX("seq"),0) AS "seq" FROM "ag_run_events" WHERE "run_id"=?`, id)
	if err != nil {
		return nil, err
	}
	policy := make(object, len(baseToolPolicy))
	for k, v := range baseToolPolicy {
		policy[k] = v
	}
	for k, v := range obj(agent["tool_policy"]) {
		policy[k] = v
	}
	tool := object{"kind": entry["kind"], "policy": policy}
	for _, key := range []string{"model", "effort"} {
		if entry[key] != nil {
			tool[key] = entry[key]
		}
	}
	brief, err := draft.dispatchBrief(ctx, tx, h, run, agent, entry, subject, assembly, configured, installedSkills, clean, name, text(app["name"]))
	if err != nil {
		return nil, err
	}
	git, err := access.forRun(ctx, tx, configured, runner, run, brief.readOnly, pending)
	if err != nil {
		return nil, err
	}
	var gitURLs any
	if git != nil {
		if len(git.OnDemand) > 0 {
			gitURLs = jsonValue(git.OnDemand)
		}
		if len(git.SSH) > 0 && !slices.Contains(requires, "gitSsh") {
			requires = append(requires, "gitSsh")
		}
	}
	prompt := brief.prompt
	history := array(run["execution_history"])
	if len(history) != 0 {
		delete(obj(history[len(history)-1]), "mountBundles")
	}
	history = append(history, object{"attempt": number(run["attempt"]), "runnerId": runnerID, "runnerName": runner["name"], "runnerOwnerUserId": runner["owner_user_id"], "runnerOwnerName": nil, "tool": entry["kind"], "toolVersion": entry["version"], "model": entry["model"], "effort": entry["effort"], "actualModels": []object{}, "dispatchedAt": at, "startedAt": nil, "finishedAt": nil, "status": "dispatched", "skills": installedSkills})
	if selection != nil {
		obj(history[len(history)-1])["selection"] = selection
	}
	if configured != nil && len(configured.Mounts) > 0 {
		obj(history[len(history)-1])["mountBundles"] = configured.Mounts
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runs" SET "runner_id"=?,"directory_key"=?,"status"='dispatched',"failure_reason"=NULL,"failure_detail"=NULL,"failure_params"=NULL,"claim_failures"=0,"available_at"=NULL,"git_credential_urls"=?,"payload_fingerprint"=?,"tool"=?,"model"=?,"effort"=?,"requires"=?,"lease_expires_at"=?,"dispatched_at"=?,"last_activity_at"=?,"updated_at"=?,"execution_history"=?,"confirmed_by_user_id"=?,"revision"="revision"+1 WHERE "id"=?`, runnerID, directoryKey, gitURLs, brief.fingerprint, entry["kind"], entry["model"], entry["effort"], jsonValue(requires), database.UTCDateTime(lease), database.UTCDateTime(at), database.UTCDateTime(at), database.UTCDateTime(at), jsonValue(history), run["confirmed_by_user_id"], id); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_agents" SET "last_claim_at"=? WHERE "id"=?`, database.UTCDateTime(at), agentID); err != nil {
		return nil, err
	}
	briefID, err := runIDGenerator(h.GenerateID)()
	if err != nil {
		return nil, err
	}
	briefValues := `VALUES(?,?,?,?,?,?,?,?,?,?)`
	if database.IsOracle(h.DB) {
		briefValues = `VALUES(?,?,?,COALESCE(TO_CLOB(?),EMPTY_CLOB()),COALESCE(TO_CLOB(?),EMPTY_CLOB()),COALESCE(TO_CLOB(?),EMPTY_CLOB()),COALESCE(TO_CLOB(?),EMPTY_CLOB()),COALESCE(TO_CLOB(?),EMPTY_CLOB()),COALESCE(TO_CLOB(?),EMPTY_CLOB()),?)`
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO "ag_run_briefs"("id","run_id","attempt","system","task","context","agent","turn","prompt","created_at") `+briefValues, briefID, id, run["attempt"], brief.system, brief.task, brief.context, brief.agent, prompt["turn"], prompt["system"], database.UTCDateTime(at)); err != nil {
		return nil, err
	}
	workspace := object{"sessionScope": run["thread_scope"], "dirs": []object{}, "env": env}
	if git != nil {
		workspace["git"] = git
	}
	if brief.workspaceKey != "" {
		workspace["key"] = brief.workspaceKey
	}
	if brief.readOnly {
		workspace["readOnly"] = true
	}
	if configured != nil && len(configured.Dirs) > 0 {
		workspace["dirs"] = configured.payloadDirs()
	}
	if clean {
		workspace["clean"] = true
	}
	if len(prepared.Passthrough) > 0 {
		workspace["passthrough"] = prepared.Passthrough
	}
	payload := object{"run": object{"id": id, "attempt": number(run["attempt"]), "maxAttempts": number(run["max_attempts"]), "priority": number(run["priority"]), "createdAt": run["created_at"], "leaseExpiresAt": lease, "requires": requires, "firstSeq": number(seq["seq"]) + 1, "acceptedFailures": []string{"sessionUnavailable", "prepareNetwork", "workspaceBusy"}}, "app": app, "subject": subject, "tool": tool, "prompt": prompt, "inputs": pending, "workspace": workspace, "skills": installedSkills, "cli": object{"name": name, "package": object{"kind": "preinstalled"}, "credential": object{"file": "." + name + "/run.json", "content": object{"token": token, "runId": id, "manifestUrl": h.Config.App.PublicAPIURL + "/cli/manifest", "expiresAt": expires}}}, "agent": object{"id": agentID, "name": agent["name"]}}
	if brief.strict {
		payload["session"] = object{"strict": true}
		if resumed := subjectBinding(h, text(run["subject_kind"])).OnQuotaResumed; resumed != nil {
			current, err := lookup(ctx, tx, `"ag_runs"`, id, "Run")
			if err != nil {
				return nil, err
			}
			if err := resumed(ctx, tx, runView(current)); err != nil {
				return nil, err
			}
		}
	}
	if configured != nil && len(configured.Mounts) > 0 {
		payload["mounts"] = configured.offers(id)
	}
	if text(run["subject_kind"]) == "conversation" && covers(runner, []string{"outputBlocks"}) {
		payload["outputBlocks"] = true
	}
	return payload, nil
}

func turnPrompt(inputs []object) string {
	var messages []string
	for _, input := range inputs {
		if message := text(input["text"]); message != "" {
			messages = append(messages, message)
		}
	}
	return strings.Join(messages, "\n\n")
}

func claimJobs(ctx context.Context, tx *sql.Tx, h *host.Host, runner object, free int, now time.Time) ([]object, error) {
	at, lease := timestamp(now), timestamp(now.Add(leaseDuration))
	id := text(runner["id"])
	candidates, err := query(ctx, tx, `SELECT "id" FROM "ag_jobs" WHERE "status"='queued' AND ("available_at" IS NULL OR "available_at"<=?) AND "executor"='build' AND (?='team' OR "actor_user_id"=?) ORDER BY "priority","created_at","id"`, database.UTCDateTime(at), runner["trust"], first(text(runner["owner_user_id"]), "0"))
	if err != nil {
		return nil, err
	}
	payloads := []object{}
	for _, candidate := range candidates {
		jobID := text(candidate["id"])
		if err = lockWork(ctx, tx, `"ag_jobs"`, jobID); err != nil {
			return nil, err
		}
		job, err := lookup(ctx, tx, `"ag_jobs"`, jobID, "Job")
		if err != nil {
			return nil, err
		}
		if text(job["status"]) != "queued" || text(job["available_at"]) > at || job["cancel_requested_at"] != nil {
			continue
		}
		runnerIDs := strs(job["runner_ids"])
		requires := strs(job["requires"])
		if len(runnerIDs) > 0 && !slices.Contains(runnerIDs, id) || !covers(runner, requires) {
			continue
		}
		spec := obj(job["spec"])
		if spec == nil || !covers(runner, []string{"jobs.build"}) {
			continue
		}
		repo := obj(spec["repo"])
		if address, ok := repo["url"].(string); ok && !runners.PolicyAllowsRepo(obj(runner["policy"])["repos"], address) {
			continue
		}
		if repo["ssh"] != nil {
			if !covers(runner, []string{"gitSsh"}) {
				continue
			}
			if !slices.Contains(requires, "gitSsh") {
				requires = append(requires, "gitSsh")
			}
		}
		refs := jobReferences(spec)
		if len(refs) > 0 {
			if !covers(runner, []string{"secrets"}) {
				continue
			}
			values, err := variables.NewService(h.DB, h.Config.SecretKeys, h.GenerateID).ForJob(ctx, tx, refs, jobID, id)
			if errors.Is(err, variables.ErrJobSecretsNotAllowed) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !slices.Contains(requires, "secrets") {
				requires = append(requires, "secrets")
			}
			applyJobSecrets(spec, values)
		}
		seq, err := one(ctx, tx, `SELECT COALESCE(MAX("seq"),0) AS "seq" FROM "ag_job_events" WHERE "job_id"=?`, jobID)
		if err != nil {
			return nil, err
		}
		held := strs(job["held_by"])
		if !slices.Contains(held, id) {
			held = append(held, id)
		}
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_jobs" SET "status"='dispatched',"runner_id"=?,"held_by"=?,"lease_expires_at"=?,"dispatched_at"=?,"last_activity_at"=?,"available_at"=NULL,"updated_at"=? WHERE "id"=?`, id, jsonValue(held), database.UTCDateTime(lease), database.UTCDateTime(at), database.UTCDateTime(at), database.UTCDateTime(at), jobID); err != nil {
			return nil, err
		}
		payload := object{"job": object{"id": jobID, "kind": "build", "spec": spec, "attempt": number(job["attempt"]), "maxAttempts": number(job["max_attempts"]), "createdAt": job["created_at"], "leaseExpiresAt": lease, "firstSeq": number(seq["seq"]) + 1, "requires": requires}, "app": appIdentity(h)}
		if title := text(job["title"]); title != "" {
			payload["title"] = title
		}
		payloads = append(payloads, payload)
		if len(payloads) >= free {
			break
		}
	}
	return payloads, nil
}

func jobReference(value any) variables.Ref {
	row := obj(value)
	return variables.Ref{Scope: text(row["scope"]), ScopeID: text(row["scopeId"]), Name: text(row["name"])}
}

func jobReferences(spec object) []variables.Ref {
	var refs []variables.Ref
	if value := obj(spec["repo"])["credentials"]; value != nil {
		refs = append(refs, jobReference(value))
	}
	env, _ := spec["env"].([]any)
	for _, value := range env {
		if secret := obj(value)["secret"]; secret != nil {
			ref := jobReference(secret)
			if !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
	}
	return refs
}

func applyJobSecrets(spec object, values map[variables.Ref]string) {
	repo := obj(spec["repo"])
	if value := repo["credentials"]; value != nil {
		auth := object{"token": values[jobReference(value)]}
		if username := obj(value)["username"]; username != nil {
			auth["username"] = username
		}
		delete(repo, "credentials")
		repo["auth"] = auth
	}
	env, _ := spec["env"].([]any)
	for i, value := range env {
		entry := obj(value)
		if secret := entry["secret"]; secret != nil {
			env[i] = object{"name": entry["name"], "value": values[jobReference(secret)], "secret": true}
		}
	}
}
func (request claimRequest) validate() error {
	if request.Free == nil || *request.Free < 0 || *request.Free > 64 {
		return invalid("free must be an integer between 0 and 64.")
	}
	for key, slot := range request.Tools {
		if key == "" || slot < 0 || slot > 64 {
			return invalid(fmt.Sprintf("Invalid free capacity for tool %s.", key))
		}
	}
	return nil
}
