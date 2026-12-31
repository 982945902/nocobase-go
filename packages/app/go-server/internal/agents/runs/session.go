package runs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/skills"
	"nocobase.local/server/internal/jsjson"
)

type runPrompt struct {
	system, task, context, agent string
	fingerprint, workspaceKey    string
	readOnly, strict             bool
	prompt                       object
}

const jsWhitespace = "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff"

func sessionFingerprint(entry object, instructions any, brief *runPrompt, installed []skills.RunSkill) string {
	data := make([]byte, 1, len(brief.system)+len(brief.agent)+128)
	data[0] = '['
	for _, value := range [...]any{entry["kind"], entry["model"], instructions, brief.system, brief.agent} {
		if value == nil {
			data = append(data, "null"...)
		} else {
			data = jsjson.AppendString(data, text(value))
		}
		data = append(data, ',')
	}
	data = append(data, '[')
	for i, skill := range installed {
		if i != 0 {
			data = append(data, ',')
		}
		data = jsjson.AppendString(append(data, '['), skill.Slug)
		data = jsjson.AppendString(append(data, ','), skill.Hash)
		data = append(data, ']')
	}
	data = append(data, ']')
	if brief.readOnly {
		data = append(data, `,{"readOnly":true}`...)
	}
	sum := sha256.Sum256(append(data, ']'))
	return hex.EncodeToString(sum[:])
}

func joinLayers(layers ...string) string {
	parts := layers[:0]
	for _, layer := range layers {
		if strings.Trim(layer, jsWhitespace) != "" {
			parts = append(parts, layer)
		}
	}
	return strings.Join(parts, "\n\n")
}

type subjectDraft struct {
	spec                       host.SubjectBrief
	claim                      host.SubjectClaim
	candidate                  string
	fingerprint                sql.NullString
	poisoned, strict, explicit bool
}

func assembleSubject(ctx context.Context, tx *sql.Tx, h *host.Host, run, runner, agent, subject, assembly object, pending []object, cli, app string) (*subjectDraft, error) {
	kind, key := text(run["subject_kind"]), text(subject["key"])
	binding := subjectBinding(h, kind)
	var claim host.SubjectClaim
	if binding.Assemble != nil || binding.SessionPolicy != nil {
		claim = subjectClaim(h, run, agent, runner, briefInputs(pending))
	}
	explicit := truth(run["fresh_session"])
	strict := run["runner_pin_id"] != nil && !explicit
	var candidate string
	var fingerprint sql.NullString
	var poisoned bool
	if strict {
		candidate = text(run["session_id"])
	} else if !explicit || kind != "conversation" && binding.Assemble != nil && !binding.RecoveryIndependent {
		err := tx.QueryRowContext(ctx, `SELECT s."session_id",s."fingerprint",s."poisoned" FROM "ag_sessions" s WHERE s."agent_id"=? AND s."runner_id"=? AND s."subject_kind"=? AND s."subject_id"=? AND s."thread_scope"=? AND EXISTS(SELECT 1 FROM "ag_runs" r WHERE r."agent_id"=s."agent_id" AND r."runner_id"=s."runner_id" AND r."subject_kind"=s."subject_kind" AND r."subject_id"=s."subject_id" AND r."thread_scope"=s."thread_scope" AND r."session_id"=s."session_id" AND r."actor_user_id"=?)`, run["agent_id"], runner["id"], kind, run["subject_id"], run["thread_scope"], run["actor_user_id"]).Scan(&candidate, &fingerprint, &poisoned)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if !explicit {
		claim.ResumeSessionID = candidate
	}
	var spec host.SubjectBrief
	var err error
	switch {
	case kind == "conversation":
		spec, err = conversationBrief(ctx, tx, h, run, obj(assembly["conversation"]), pending, text(agent["name"]), key, app, cli)
	case binding.Assemble != nil:
		spec, err = binding.Assemble(ctx, tx, claim)
	default:
		spec.Turn = turnPrompt(pending)
	}
	if err != nil {
		return nil, err
	}
	return &subjectDraft{spec: spec, claim: claim, candidate: candidate, fingerprint: fingerprint, poisoned: poisoned, strict: strict, explicit: explicit}, nil
}

func (d *subjectDraft) dispatchBrief(ctx context.Context, tx *sql.Tx, h *host.Host, run, agent, entry, subject, assembly object, workspace *configuredWorkspace, installed []skills.RunSkill, clean bool, cli, app string) (*runPrompt, error) {
	kind, key := text(run["subject_kind"]), text(subject["key"])
	binding := subjectBinding(h, kind)
	spec, claim := d.spec, d.claim
	strict, explicit, candidate := d.strict, d.explicit, d.candidate
	var err error
	render := func(spec host.SubjectBrief) *runPrompt {
		brief := &runPrompt{task: strings.Trim(spec.Task, jsWhitespace), context: strings.Trim(spec.Context, jsWhitespace), readOnly: spec.ReadOnly || workspace != nil && workspace.ReadOnly, strict: strict, workspaceKey: spec.WorkspaceKey}
		if spec.System != nil {
			brief.system = *spec.System
		} else {
			brief.system = subjectRules(text(agent["name"]), first(spec.Noun, kind), first(spec.Key, key), app, cli, workspace, installed, spec.Guidance, false)
		}
		if instructions := strings.Trim(text(agent["instructions"]), jsWhitespace); instructions != "" {
			brief.agent = agentLayerPrefix + "\n\n" + instructions
		}
		return brief
	}
	brief := render(spec)
	initialFingerprint := sessionFingerprint(entry, agent["instructions"], brief, installed)
	resume := strict && candidate != "" || !strict && !explicit && !spec.StartFresh && (binding.SessionPolicy == nil || binding.SessionPolicy(claim) != "fresh") && !clean && candidate != "" && !d.poisoned && d.fingerprint.String == initialFingerprint
	if candidate != "" && !strict && kind != "conversation" && binding.Assemble != nil && !binding.RecoveryIndependent && (!resume || spec.RecoveryContext == "") {
		claim.FreshSession = true
		claim.ResumeSessionID = ""
		fresh, err := binding.Assemble(ctx, tx, claim)
		if err != nil {
			return nil, err
		}
		if fresh.Key != spec.Key || fresh.WorkspaceKey != spec.WorkspaceKey || fresh.ReadOnly != spec.ReadOnly || !slices.Equal(fresh.Dirs, spec.Dirs) || !slices.Equal(fresh.Scopes, spec.Scopes) {
			return nil, errors.New("recovery changed subject or workspace authority")
		}
		if resume {
			recovery := first(fresh.RecoveryContext, strings.Trim(fresh.Context, jsWhitespace))
			if strings.Trim(recovery, jsWhitespace) != "" && recovery != brief.context {
				spec.RecoveryContext = recovery
			}
		} else {

			spec = fresh
			brief = render(spec)
		}
	}
	brief.fingerprint = initialFingerprint
	if spec.Key != "" {
		key = spec.Key
		subject["key"] = key
	}
	if spec.Title != "" {
		subject["title"] = spec.Title
	}
	if spec.URL != "" {
		subject["url"] = spec.URL
	}
	var system string
	if spec.BriefLayout == "stable-prefix" && spec.System == nil {
		stable := subjectRules(text(agent["name"]), first(spec.Noun, kind), key, app, cli, workspace, installed, spec.Guidance, true)
		var prefs string
		if brief.agent != "" {
			prefs = stableAgentLayerPrefix + brief.agent[len(agentLayerPrefix):]
		}
		system = joinLayers(prefs, stable, brief.task, brief.context)
	} else {
		system = joinLayers(brief.system, brief.task, brief.context, brief.agent)
	}
	turn, note := spec.Turn, spec.Fresh
	prompt := object{"system": system, "session": "fresh"}
	if strict || resume {
		prompt["session"] = "resume"
	}
	if resume {
		prompt["resumeSessionId"] = candidate
		note = spec.Resumed
		if !brief.strict && spec.RecoveryContext != "" {
			prompt["recoveryContext"] = spec.RecoveryContext
		}
	} else if kind == "conversation" {
		spec.PreviousSummary, err = conversationSummary(ctx, tx, h.DB, run, assembly["projectId"] != nil)
		if err != nil {
			return nil, err
		}
	}
	if spec.PreviousSummary != "" {
		turn += "\n\nWhat earlier runs on this already did:\n\n" + spec.PreviousSummary
	}
	history := array(run["execution_history"])
	if len(history) != 0 {
		last := obj(history[len(history)-1])
		if last["failureReason"] == "runnerUpgrade" && number(last["attempt"]) == number(run["attempt"])-1 {
			turn += "\n\nThe previous attempt was interrupted by a runner upgrade. Continue from the current state."
		}
	}
	if brief.strict {
		turn += "\n\nQuota recovery: continue the interrupted step from the existing session, progress and files."
	}
	if note != "" {
		turn += "\n\n" + note
	}
	prompt["turn"] = turn
	brief.prompt = prompt
	return brief, nil
}
