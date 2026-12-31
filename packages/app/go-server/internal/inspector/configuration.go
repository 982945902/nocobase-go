package inspector

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/permissionsets"
)

type configuredSet struct {
	Key     string                  `json:"key"`
	Title   json.RawMessage         `json:"title,omitempty"`
	Hidden  bool                    `json:"hidden,omitempty"`
	Sources []authorization.Subject `json:"sources"`
}

type configuredAccess struct {
	Unrestricted bool                     `json:"unrestricted"`
	Types        []string                 `json:"types"`
	Resources    []authorization.Resource `json:"resources"`
	Identity     struct {
		Subjects []authorization.Subject `json:"subjects"`
	} `json:"identity"`
	Sets       []configuredSet       `json:"sets"`
	Credential *apikeys.InspectedKey `json:"credential,omitempty"`
}

func (h *handler) configured(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	query := r.URL.Query()
	subject := authorization.Subject{Type: query.Get("subjectType"), ID: query.Get("subjectId")}
	if subject.Type == "" {
		return invalid("subjectType", "Expected a non-empty subject type.")
	}
	if subject.ID == "" {
		return invalid("subjectId", "Expected a non-empty subject id.")
	}
	key, err := h.key(ctx, subject)
	if err != nil {
		return err
	}
	if key != nil {
		subject = key.Holder
	}
	permissions, err := h.authz.ResolveInspection(ctx, subject)
	if err != nil {
		return err
	}
	holders, err := permissions.Subjects()
	if err != nil {
		return err
	}
	sources, err := permissionsets.SetSources(ctx, h.db, holders)
	if err != nil {
		return err
	}
	result := configuredAccess{Unrestricted: permissions.IsUnrestricted(), Types: []string{}, Resources: []authorization.Resource{}, Sets: []configuredSet{}, Credential: key}
	result.Identity.Subjects = holders[1:]
	seenResources := map[authorization.Resource]bool{}
	seenTypes := map[string]bool{}
	for _, name := range permissions.PermissionSets() {
		set, err := permissionsets.StoredSet(ctx, h.db, h.authz, name)
		if err != nil {
			return err
		}
		from := sources[name]
		if from == nil {
			from = []authorization.Subject{}
		}
		result.Sets = append(result.Sets, configuredSet{Key: name, Title: set.Title, Hidden: set.Protection != nil && set.Protection.Hidden, Sources: from})
		for _, grant := range set.Grants {
			resource := grant.Resource
			if len(grant.Actions) == 0 || seenResources[resource] {
				continue
			}
			seenResources[resource] = true
			result.Resources = append(result.Resources, resource)
			if !seenTypes[resource.Type] {
				seenTypes[resource.Type] = true
				result.Types = append(result.Types, resource.Type)
			}
		}
	}
	return respond(w, result)
}

type storedIssue struct {
	PermissionSet string                  `json:"permissionSet"`
	Title         json.RawMessage         `json:"title,omitempty"`
	Resource      *authorization.Resource `json:"resource,omitempty"`
	Action        string                  `json:"action,omitempty"`
	Field         string                  `json:"field,omitempty"`
	Code          string                  `json:"code"`
	Reason        string                  `json:"reason"`
	Problem       map[string]string       `json:"problem,omitempty"`
}

func (h *handler) storedIssues(ctx context.Context) ([]storedIssue, error) {
	sets, err := permissionsets.StoredSets(ctx, h.db)
	if err != nil {
		return nil, err
	}
	var catalog *collection.Catalog
	issues := []storedIssue{}
	for _, set := range sets {
		for gi, grant := range set.Grants {
			for ai, action := range grant.Actions {
				check := authorization.Check{Resource: grant.Resource, Action: action.Action}
				switch check.Resource.Type {
				case "resource", "composite":
					reason, problem := ExplainGrant(h.authz, check, action.Policy)
					if reason != "" {
						issue := storedIssue{PermissionSet: set.Key, Title: set.Title, Resource: &grant.Resource, Action: action.Action, Code: "INVALID_POLICY", Reason: reason, Problem: problem}
						if problem["code"] == "UNKNOWN_ACTION" {
							issue.Code = "UNKNOWN_ACTION"
						}
						issues = append(issues, issue)
					}
				case "database.collection":
					if check.Resource.ID == "*" || (action.Action != "create" && action.Action != "update") {
						continue
					}
					var node map[string]json.RawMessage
					if json.Unmarshal(action.Policy, &node) != nil || string(node["type"]) != `"database"` {
						continue
					}
					if catalog == nil {
						catalog, err = h.authz.RecordCollections(ctx)
						if err != nil {
							return nil, err
						}
					}
					if target, found := catalog.Lookup(check.Resource.ID); found {
						path := fmt.Sprintf("grants.%d.actions.%d.policy", gi, ai)
						for _, issue := range writeProblems(target, node, path) {
							issue.PermissionSet, issue.Title, issue.Code = set.Key, set.Title, "INVALID_WRITE_GRANT"
							issues = append(issues, issue)
						}
					}
				}
			}
		}
	}
	return issues, nil
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	issues, err := h.storedIssues(ctx)
	if err != nil {
		return err
	}
	actions := h.authz.RegisteredActions()
	placed := permissionsets.ResourceSections(actions)
	missing := map[authorization.Resource]bool{}
	for check := range actions {
		if placed[check.Resource] == "" {
			missing[check.Resource] = true
		}
	}
	unplaced := make([]authorization.Resource, 0, len(missing))
	for resource := range missing {
		unplaced = append(unplaced, resource)
	}
	slices.SortFunc(unplaced, func(a, b authorization.Resource) int {
		if n := cmp.Compare(a.Type, b.Type); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return respond(w, struct {
		StoredGrants []storedIssue            `json:"storedGrants"`
		Unplaced     []authorization.Resource `json:"unplaced"`
	}{issues, unplaced})
}

func ExplainGrant(service *authorization.Service, check authorization.Check, policy json.RawMessage) (string, map[string]string) {
	entry, known := service.LookupAction(check)
	if !known {
		name := check.Resource.ID + "." + check.Action
		return "Unknown composite resource action: " + name, map[string]string{"code": "UNKNOWN_ACTION", "action": name}
	}
	if !authorization.ValidGrantPolicy(policy, check, entry) {
		return policyProblem(policy, check, entry)
	}
	return "", nil
}

func policyProblem(raw json.RawMessage, check authorization.Check, entry authorization.ActionOptions) (string, map[string]string) {
	var policy struct {
		Type   string                     `json:"type"`
		Scopes map[string]json.RawMessage `json:"scopes"`
	}
	if json.Unmarshal(raw, &policy) != nil || policy.Type != "composite" || policy.Scopes == nil {
		return "Invalid composite resource grant policy", map[string]string{"code": "INVALID_POLICY"}
	}
	slot := entry.RecordScopeKey()
	if _, found := policy.Scopes[slot]; found && check.Resource.Type == "resource" && slot != check.Resource.ID {
		if _, duplicate := policy.Scopes[check.Resource.ID]; duplicate {
			return "Duplicate scope", map[string]string{"code": "DUPLICATE_DATA_SCOPE", "scope": check.Action + "." + slot}
		}
	}
	for _, scope := range slices.Sorted(maps.Keys(policy.Scopes)) {
		value := policy.Scopes[scope]
		if check.Resource.Type == "resource" && scope == check.Resource.ID && slot != "" {
			scope = slot
		}
		name := check.Action + "." + scope
		if entry.Operation == "create" || slot == "" || scope != slot {
			return "Unknown data scope: " + name, map[string]string{"code": "UNKNOWN_DATA_SCOPE", "scope": name}
		}
		var key string
		if json.Unmarshal(value, &key) != nil {
			var picked struct{ Type, Key string }
			if json.Unmarshal(value, &picked) == nil && picked.Type == "recordAccess" {
				key = picked.Key
			}
		}
		if key != "" && !slices.Contains(entry.RecordAccess, key) {
			return fmt.Sprintf("Data scope %s does not offer %s", name, key), map[string]string{"code": "DATA_SCOPE_NOT_OFFERED", "scope": name, "selection": key}
		}
		return "Invalid value for data scope " + name, map[string]string{"code": "INVALID_DATA_SCOPE_VALUE", "scope": name}
	}
	return "Invalid composite resource grant policy", map[string]string{"code": "INVALID_POLICY"}
}
