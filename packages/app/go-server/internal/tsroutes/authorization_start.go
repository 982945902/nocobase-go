package tsroutes

import (
	"context"
	"encoding/json"

	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/inspector"
	"nocobase.local/server/internal/permissionsets"
)

type AuthorizationStartup struct {
	Production   bool
	declarations []json.RawMessage
	writes       map[authorization.Check][]authorization.Grant
}

func (s *AuthorizationStartup) collect(layout json.RawMessage, b *AuthorizationBinding) error {
	if len(layout) != 0 {
		s.declarations = append(s.declarations, layout)
	}
	for check, scopes := range b.scopes {
		for _, scope := range scopes {
			if scope.On != "create" && scope.On != "update" {
				continue
			}
			policy := map[string]any{"type": "database", "fields": scope.Fields}
			if scope.Relations != nil {
				policy["relations"] = scope.Relations
			}
			raw, err := json.Marshal(policy)
			if err != nil {
				return err
			}
			if s.writes == nil {
				s.writes = make(map[authorization.Check][]authorization.Grant)
			}
			s.writes[check] = append(s.writes[check], authorization.Grant{Resource: authorization.Resource{Type: "database.collection", ID: scope.collection}, Actions: []authorization.GrantAction{{Action: scope.On, Policy: raw}}})
		}
	}
	return nil
}

func (b *AuthorizationBinding) startupSnapshot(ctx context.Context) (map[string]any, error) {
	sets, err := permissionsets.StoredSets(ctx, b.Inspector.DB)
	if err != nil {
		return nil, err
	}
	type action struct {
		authorization.Check
		Requires []string              `json:"requires,omitempty"`
		Writes   []authorization.Grant `json:"grants,omitempty"`
	}
	entries := b.Service.CatalogActions()
	actions := make([]action, 0, len(entries))
	for _, entry := range entries {
		actions = append(actions, action{entry.Check, entry.Requires, b.Startup.writes[entry.Check]})
	}
	var problems []map[string]any
	writes := false
	for i, set := range sets {
		for j, grant := range set.Grants {
			for k, item := range grant.Actions {
				check := authorization.Check{Resource: grant.Resource, Action: item.Action}
				switch grant.Resource.Type {
				case "resource", "composite":
					reason, problem := inspector.ExplainGrant(b.Service, check, item.Policy)
					grant.Actions[k].Policy = nil
					if reason != "" {
						problems = append(problems, map[string]any{"set": i, "grant": j, "action": k, "message": reason, "problem": problem})
					} else if len(b.Startup.writes[check]) != 0 {
						writes = true
					}
				case "database.collection":
					if grant.Resource.ID != "*" && (item.Action == "create" || item.Action == "update") && len(item.Policy) > 0 {
						writes = true
					} else {
						grant.Actions[k].Policy = nil
					}
				default:
					grant.Actions[k].Policy = nil
				}
			}
		}
	}
	result := map[string]any{"production": b.Startup.Production, "declarations": b.Startup.declarations, "actions": actions, "sets": sets, "problems": problems}
	if writes {
		catalog, err := b.Service.RecordCollections(ctx)
		if err != nil {
			return nil, err
		}
		definitions := map[string]any{}
		for _, name := range catalog.Names() {
			c, _ := catalog.Lookup(name)
			definitions[name] = c.WriteDefinition()
		}
		result["collections"] = definitions
	}
	return result, nil
}
