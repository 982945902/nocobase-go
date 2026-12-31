package tsroutes

import (
	"context"

	"errors"
	"fmt"
	"slices"

	"nocobase.local/server/internal/agents/host"
)

type agentSubject struct {
	Kind                            string
	RecoveryIndependent, Workspaces bool
}

func (s *serviceRuntime) callSubject(ctx context.Context, kind, operation string, claim any, keys []string, out any) error {
	if !s.ready.Load() {
		return errors.New("agent subject provider is not ready")
	}
	return s.isolatedRead(ctx, map[string]any{"agentSubject": map[string]any{"kind": kind, "operation": operation, "claim": claim, "keys": keys}}, out)
}

func (s *serviceRuntime) registerSubjects(list []agentSubject) error {
	if s.options.InspectSubscriptions {
		return nil
	}
	for _, spec := range list {
		kind := spec.Kind
		registry := s.options.AgentSubjects
		if kind == "" || kind == "conversation" || kind == "*" || registry == nil || !slices.Contains(s.options.SubjectGrants, kind) {
			return fmt.Errorf("plugin %s cannot register agent subject %q", s.owner, kind)
		}
		if _, exists := registry[kind]; exists {
			return fmt.Errorf("agent subject %q already registered", kind)
		}
		binding := host.SubjectBinding{RecoveryIndependent: spec.RecoveryIndependent, RequireResourceGrant: true}
		binding.Assemble = func(ctx context.Context, _ host.SubjectConnection, c host.SubjectClaim) (host.SubjectBrief, error) {
			inputs := make([]map[string]any, len(c.Inputs))
			for i, in := range c.Inputs {
				inputs[i] = map[string]any{"id": in.ID, "at": in.At, "type": in.Type, "actor": map[string]string{"kind": in.ActorKind, "id": in.ActorID, "name": in.ActorName}, "text": in.Text, "payload": in.Payload}
			}
			claim := map[string]any{"run": c.Run, "agent": c.Agent, "runner": c.Runner, "inputs": inputs, "cli": c.CLI, "appName": c.AppName}
			if c.ResumeSessionID != "" {
				claim["resumeSessionId"] = c.ResumeSessionID
			}
			if c.FreshSession {
				claim["freshSession"] = true
			}
			var b host.SubjectBrief
			err := s.callSubject(ctx, kind, "assemble", claim, nil, &b)
			return b, err
		}
		if spec.Workspaces {
			binding.Workspaces = &host.SubjectWorkspaces{
				ResolveKeys: func(ctx context.Context, _ host.SubjectConnection, keys []string) (map[string][]string, error) {
					var result map[string][]string
					err := s.callSubject(ctx, kind, "resolveKeys", nil, keys, &result)
					return result, err
				},
				Settled: func(ctx context.Context, _ host.SubjectConnection, ids []string) (map[string]bool, error) {
					var values []string
					if err := s.callSubject(ctx, kind, "settled", nil, ids, &values); err != nil {
						return nil, err
					}
					result := make(map[string]bool, len(values))
					for _, id := range values {
						if !slices.Contains(ids, id) {
							return nil, errors.New("unknown subject settlement")
						}
						result[id] = true
					}
					return result, nil
				},
			}
		}
		registry[kind] = binding
	}
	return nil
}
