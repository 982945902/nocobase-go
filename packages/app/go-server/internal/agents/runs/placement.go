package runs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/database"
)

func queueStart(run object) time.Time {
	start, _ := time.Parse(time.RFC3339Nano, first(text(run["queue_entered_at"]), text(run["created_at"])))
	if available, err := time.Parse(time.RFC3339Nano, text(run["available_at"])); err == nil && available.After(start) {
		return available
	}
	return start
}

func briefInputs(pending []object) []host.SubjectInput {
	inputs := make([]host.SubjectInput, len(pending))
	for i, row := range pending {
		actor := obj(row["actor"])
		inputs[i] = host.SubjectInput{ID: text(row["id"]), At: text(row["at"]), Type: text(row["type"]), ActorKind: text(actor["kind"]), ActorID: text(actor["id"]), ActorName: text(actor["name"]), Text: text(row["text"]), Payload: row["payload"]}
	}
	return inputs
}

const placementColumns = `r.id,r.name,r.os,r.arch,r.version,r.protocol_version,r.status,r.tools,r.enabled_tools,r.features,r.trust,r.owner_user_id,r.slots,r.tool_slots,r.policy,r.load,r.workspace_usage,r.variables,r.quota_usage,r.quota_limits,r.unavailable_models`

// Only a location with immediate room can make another machine stand aside.
func placementPeers(ctx context.Context, c connection, page []object, claimant string, now time.Time) (map[string]object, error) {
	var ids []any
	peers := make(map[string]object)
	for _, run := range page {
		id := text(run["preferred_runner"])
		if id == "" || id == claimant || run["runner_pin_id"] != nil || run["conversation_runner"] != nil || truth(run["busy"]) || truth(run["at_limit"]) {
			continue
		}
		if _, ok := peers[id]; !ok {
			ids = append(ids, id)
			peers[id] = nil
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := query(ctx, c, `SELECT `+placementColumns+`,held.tools AS held_tools FROM ag_runners r
 CROSS JOIN LATERAL (SELECT SUM(n) AS total,json_object_agg(COALESCE(tool,''),n) AS tools FROM
 (SELECT tool,COUNT(*) AS n FROM ag_runs WHERE runner_id=r.id AND status IN ('running','dispatched') GROUP BY tool) counts) held
 WHERE r.id IN (`+placeholders(len(ids))+`) AND r.status='online' AND r.last_seen_at>?
 AND r.slots>COALESCE(held.total,0)+(SELECT COUNT(*) FROM ag_jobs WHERE runner_id=r.id AND status IN ('running','dispatched'))`, append(ids, database.UTCDateTime(timestamp(now.Add(-runnerOfflineAfter))))...)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		load := obj(r["load"])
		if runnerDraining(r) || load["free"] != nil && number(load["free"]) <= 0 {
			continue
		}
		peers[text(r["id"])] = r
	}
	return peers, nil
}

type placementNeeds struct {
	skills, secrets, team bool
	variables             []string
}

// Resolve the winning source per name without selecting encrypted values or opening a delivery.
func peerNeeds(ctx context.Context, c connection, agentID, project any, workspace *configuredWorkspace) (placementNeeds, bool, error) {
	var needs placementNeeds
	targets := workspace.variableTargets(text(agentID), text(project))
	rows, err := query(ctx, c, `WITH scopes(scope,scope_id,priority) AS (
 SELECT value->>'scope',value->>'scopeId',ordinality FROM jsonb_array_elements(?::jsonb) WITH ORDINALITY),
 sources AS (SELECT name,priority,team_runners_only AS restricted,FALSE AS local FROM scopes JOIN ag_secrets USING(scope,scope_id)
 UNION ALL SELECT name,priority,FALSE,TRUE FROM scopes JOIN ag_runner_variables USING(scope,scope_id)),
 winners AS (SELECT DISTINCT ON(name) name,restricted,local FROM sources ORDER BY name,priority DESC,local DESC)
 SELECT name,restricted,local,FALSE AS skill,FALSE AS missing FROM winners
 UNION ALL SELECT NULL,FALSE,FALSE,TRUE,v.content_hash IS NULL FROM ag_skill_attachments a JOIN ag_skills s ON s.id=a.skill_id
 LEFT JOIN ag_skill_versions v ON v.skill_id=s.id AND v.version=s.current_version
 WHERE (a.scope='global' AND a.scope_id='default') OR (a.scope,a.scope_id) IN (SELECT scope,scope_id FROM scopes WHERE scope<>'agent' AND scope_id<>'')`, jsonValue(targets))
	if err != nil {
		return needs, false, err
	}
	for _, row := range rows {
		switch {
		case truth(row["missing"]):
			return needs, false, nil
		case truth(row["skill"]):
			needs.skills = true
		case truth(row["local"]):
			needs.variables = append(needs.variables, text(row["name"]))
		default:
			needs.secrets = true
			needs.team = needs.team || truth(row["restricted"])
		}
	}
	return needs, true, nil
}

func compatiblePeer(runner, run, agent object) bool {
	return runners.SupportsProtocol(number(runner["protocol_version"])) && !runnerLowOnDisk(runner) && (runner["trust"] == "team" || runner["owner_user_id"] == run["actor_user_id"]) && runnerAllowsAgent(runner, agent) && covers(runner, strs(run["requires"]))
}

func (n *placementNeeds) fits(ctx context.Context, c connection, h *host.Host, runner, run, agent object, inputs []host.SubjectInput, allowUnknown bool) (bool, error) {
	kind, id := text(run["subject_kind"]), text(run["subject_id"])
	key := kind + ":" + id
	var spec host.SubjectBrief
	dynamic := kind != "conversation" && subjectBinding(h, kind).Assemble != nil
	if kind == "conversation" {
		key = "chat-" + id
	} else if dynamic {
		claim := subjectClaim(h, run, agent, runner, inputs)
		claim.Run = runView(run)
		var err error
		spec, err = subjectBinding(h, kind).Assemble(ctx, c, claim)
		if err != nil {
			return allowUnknown, ctx.Err()
		}
		if spec.WorkspaceKey != "" && !covers(runner, []string{"workspaceKey"}) {
			return false, nil
		}
		key = first(spec.Key, key)
	}
	w, err := subjectWorkspace(h, run, spec)
	if errors.Is(err, errClaimChanged) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !fitsWorkspace(runner, object{"key": key}, w) {
		return false, nil
	}
	if dynamic || !allowUnknown {
		var ok bool
		*n, ok, err = peerNeeds(ctx, c, run["agent_id"], run["project_id"], w)
		if err != nil || !ok {
			return false, err
		}
	}
	if n.team && runner["trust"] != "team" || n.skills && !covers(runner, []string{"skills"}) || n.secrets && !covers(runner, []string{"secrets"}) {
		return false, nil
	}
	if len(n.variables) > 0 {
		if runner["variables"] == nil {
			return allowUnknown, nil
		}
		provided := array(runner["variables"])
		for _, name := range n.variables {
			if !has(provided, name) {
				return false, nil
			}
		}
	}
	return true, nil
}

func readyPeer(ctx context.Context, h *host.Host, peer, candidate, agent object, now time.Time) (bool, error) {
	if !compatiblePeer(peer, candidate, agent) {
		return false, nil
	}
	used, room := map[string]int{}, map[string]int{}
	for tool, n := range obj(peer["held_tools"]) {
		used[tool] = number(n)
	}
	for tool, sample := range obj(peer["load"]) {
		if v := obj(sample)["free"]; v != nil {
			room[tool] = number(v)
		}
	}
	entry := chooseTool(peer, agent, candidate, room, used, now)
	if entry == nil {
		return false, nil
	}
	run, err := one(ctx, h.DB, `SELECT * FROM ag_runs WHERE id=? AND status='queued'`, candidate["id"])
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if run["comment_root_run_id"] != nil {
		root, current, err := commentAuthority(ctx, h.DB, h, run)
		if err != nil || !current {
			return false, err
		}
		if root["comment_execution"] != "requester" && run["actor_user_id"] == root["owner_user_id"] {
			decision, err := commentDecision(ctx, h.DB, root)
			if err != nil || decision == "rejected" {
				return false, err
			}
			if decision != "confirmed" && peer["trust"] != "team" {
				own, err := ownerComment(ctx, h.DB, root)
				if err != nil || !own {
					return false, err
				}
			}
		}
	}
	var needs placementNeeds
	run["project_id"] = candidate["project_id"]
	var pending []object
	if subjectBinding(h, text(run["subject_kind"])).Assemble != nil || isFallback(h, run, agent, entry) {
		pending, err = query(ctx, h.DB, `SELECT * FROM ag_run_inputs WHERE run_id=? AND handled_at IS NULL ORDER BY created_at,id`, run["id"])
		if err != nil {
			return false, err
		}
		for i, row := range pending {
			pending[i] = inputView(row, true)
		}

	}
	if fits, err := needs.fits(ctx, h.DB, h, peer, run, agent, briefInputs(pending), false); err != nil || !fits {
		return false, err
	}
	if !isFallback(h, run, agent, entry) {
		return true, nil
	}

	_, wait, err := modelAdmission(ctx, h.DB, h, run, agent, needs, pending, now)
	return !wait, err
}

func isFallback(h *host.Host, run, agent, entry object) bool {
	if h.SelectionPolicies[text(run["agent_id"])] == nil || run["runner_pin_id"] != nil && !truth(run["fresh_session"]) {
		return false
	}
	entries := array(agent["model_entries"])
	if len(entries) < 2 {
		return false
	}
	preferred := obj(entries[0])
	return entry["kind"] != preferred["tool"] || text(entry["model"]) != text(preferred["model"])
}

// A busy compatible machine still counts until the preferred model's queue window expires.
func modelAdmission(ctx context.Context, c connection, h *host.Host, run, agent object, needs placementNeeds, pending []object, now time.Time) (object, bool, error) {
	threshold, err := h.SelectionPolicies[text(run["agent_id"])](ctx, c, runView(run))
	if err != nil {
		return nil, false, err
	}
	start := queueStart(run)
	elapsed := max(int64(0), now.UnixMilli()-start.UnixMilli())
	preferred := obj(array(agent["model_entries"])[0])
	machines, err := query(ctx, c, `SELECT `+placementColumns+` FROM ag_runners r WHERE r.status='online' AND r.last_seen_at>?`, database.UTCDateTime(timestamp(now.Add(-runnerOfflineAfter))))
	if err != nil {
		return nil, false, err
	}
	single := object{"id": agent["id"], "name": agent["name"], "runner_ids": agent["runner_ids"], "model_entries": jsonValue([]object{preferred})}
	reserved := upgradeRunner(run, now)
	if reserved != "" {
		active, err := upgradeReservation(ctx, c, run, "", now)
		if err != nil {
			return nil, false, err
		}
		if !active {
			reserved = ""
		}
	}
	var inputs []host.SubjectInput
	reason := "preferredUnavailable"
	for _, r := range machines {
		if reserved != "" && r["id"] != reserved || !compatiblePeer(r, run, agent) || chooseTool(r, single, run, nil, nil, now) == nil {
			continue
		}
		if inputs == nil {
			inputs = briefInputs(pending)
		}
		fits, err := needs.fits(ctx, c, h, r, run, agent, inputs, true)
		if err != nil {
			return nil, false, err
		}
		if !fits {
			continue
		}
		if elapsed < threshold.Milliseconds() {
			return nil, true, nil
		}
		reason = "preferredQueued"
		break
	}
	return object{"reason": reason, "preferredTool": preferred["tool"], "preferredModel": preferred["model"], "queueEnteredAt": timestamp(start), "waitedSeconds": float64(elapsed) / 1000}, false, nil
}
