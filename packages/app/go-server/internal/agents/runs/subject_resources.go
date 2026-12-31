package runs

import (
	"context"
	"errors"
	"regexp"
	"slices"

	"nocobase.local/server/internal/agents/host"
)

var workspaceName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func subjectWorkspace(h *host.Host, run object, spec host.SubjectBrief) (*configuredWorkspace, error) {
	w, err := configuredRunWorkspace(h, run)
	if err != nil {
		return nil, err
	}
	if k := spec.WorkspaceKey; k != "" && (k == "." || k == ".." || !workspaceName.MatchString(k)) {
		return nil, errors.New("invalid subject workspace key")
	}
	kind := text(run["subject_kind"])
	if subjectBinding(h, kind).RequireResourceGrant {
		if w == nil && (len(spec.Dirs) > 0 || len(spec.Scopes) > 0 || spec.WorkspaceKey != "" || obj(obj(h.Config.Setting("agents.runWorkspaces").Value)[kind])[text(run["subject_id"])] != nil) {
			return nil, errClaimChanged
		}
		if w != nil {
			if !slices.Equal(w.Dirs, spec.Dirs) {
				return nil, errors.New("agent subject requested undeclared directories")
			}
			for _, target := range spec.Scopes {
				if !slices.Contains(w.AllowedScopes, target) {
					return nil, errors.New("agent subject requested undeclared scope")
				}
			}
		}
	}
	if spec.Dirs == nil && len(spec.Scopes) == 0 {
		return w, nil
	}
	if w == nil {
		if obj(obj(h.Config.Setting("agents.runWorkspaces").Value)[text(run["subject_kind"])])[text(run["subject_id"])] != nil {
			return nil, errClaimChanged
		}
		w = &configuredWorkspace{}
	}
	if spec.Dirs != nil {
		if len(w.Dirs) > 0 {
			if !slices.Equal(w.Dirs, spec.Dirs) {
				return nil, errors.New("subject directories conflict with configured workspace")
			}
		} else {
			w.Dirs = spec.Dirs
			if _, err = validateWorkspace(w); err != nil {
				return nil, err
			}
		}
	}
	for _, scope := range spec.Scopes {
		switch scope.Scope {
		case "", "global", "agent", "workdir":
			return nil, errors.New("invalid subject resource scope")
		}
		if scope.ScopeID == "" {
			return nil, errors.New("missing subject scope ID")
		}
	}
	w.subjectScopes = spec.Scopes
	return w, nil
}

func currentSubjectData(ctx context.Context, h *host.Host, run object, binding host.SubjectBinding) (object, error) {
	agent, err := lookup(ctx, h.DB, `"ag_agents"`, text(run["agent_id"]), "Agent")
	if err != nil {
		return nil, err
	}
	runner, err := lookup(ctx, h.DB, `"ag_runners"`, text(run["runner_id"]), "Runner")
	if err != nil {
		return nil, err
	}
	rows, err := query(ctx, h.DB, `SELECT * FROM ag_run_inputs WHERE run_id=? AND handled_at IS NULL ORDER BY created_at,id`, run["id"])
	if err != nil {
		return nil, err
	}
	inputs := make([]host.SubjectInput, len(rows))
	for i, row := range rows {
		inputs[i] = subjectInput(row)
	}
	claim := subjectClaim(h, run, agent, runner, inputs)
	claim.Run = runView(run)
	spec, err := binding.Assemble(ctx, h.DB, claim)
	if err != nil {
		return nil, err
	}
	if spec.Data == nil {
		return object{}, nil
	}
	return spec.Data, nil
}
