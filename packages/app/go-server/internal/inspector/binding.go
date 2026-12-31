package inspector

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"nocobase.local/server/internal/apikeys"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/permissionsets"
)

type Binding struct {
	DB            *sql.DB
	Authorization *authorization.Service
	Keys          *apikeys.Binding
}

type Invocation struct {
	handler
	path        string
	key         *apikeys.InspectedKey
	inspected   evaluatedSubject
	holders     []authorization.Subject
	catalog     func() (*collection.Catalog, error)
	checks      int
	protections map[string]any
}

func (b *Binding) Open(ctx context.Context, path string) *Invocation {
	i := &Invocation{handler: handler{db: b.DB, authz: b.Authorization}, path: strings.TrimPrefix(path, "/authorization/inspector/"), catalog: sync.OnceValues(func() (*collection.Catalog, error) { return b.Authorization.RecordCollections(ctx) })}
	if b.Keys != nil {
		i.keys = b.Keys.Service
	}
	return i
}

func (i *Invocation) resolve(ctx context.Context, subject authorization.Subject) (any, error) {
	if i.inspected.permissions != nil || subject.ID == "" || subject.Type == "" || i.key != nil && (i.path != "configuredAccess" || i.key.Holder != subject) {
		return nil, errors.New("invalid inspection subject")
	}
	p, err := i.authz.ResolveInspection(ctx, subject)
	if err != nil {
		return nil, err
	}
	i.inspected.permissions = p
	i.holders, err = p.Subjects()
	if err != nil {
		return nil, err
	}
	additional := i.holders[1:]
	if subject.Type == "user" && len(additional) > 0 && additional[0].Type == "authenticated" {
		additional = additional[1:]
	}
	return additional, nil
}

func (i *Invocation) Read(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Op, ID, Scope, Key string
		Subject            authorization.Subject
		Check              authorization.Check
		IDs                []string
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	switch i.path {
	case "health":
		switch in.Op {
		case "issues":
			return i.storedIssues(ctx)
		case "resources":
			actions := i.authz.RegisteredActions()
			sections := permissionsets.ResourceSections(actions)
			type item struct {
				authorization.Resource
				Actions []string `json:"actions"`
				Section string   `json:"section,omitempty"`
			}
			resources := map[authorization.Resource]*item{}
			out := make([]*item, 0, len(sections))
			for _, entry := range i.authz.CatalogActions() {
				r := entry.Resource
				if resources[r] == nil {
					resources[r] = &item{Resource: r, Section: sections[r]}
					out = append(out, resources[r])
				}
				resources[r].Actions = append(resources[r].Actions, entry.Action)
			}
			return out, nil
		}
	case "configuredAccess", "decide", "batchDecide", "records":
		switch in.Op {
		case "key":
			if i.keys == nil || i.key != nil || i.inspected.permissions != nil || in.ID == "" {
				return nil, errors.New("invalid inspected key")
			}
			key, err := i.keys.InspectKey(ctx, in.ID)
			if err != nil || key == nil {
				return nil, err
			}
			i.key = key
			if i.path != "configuredAccess" && key.State == "active" {
				i.inspected.permissions, err = i.keys.InspectionPermissions(ctx, key)
				if err != nil {
					return nil, err
				}
			}
			return key, nil
		case "subjects":
			return i.resolve(ctx, in.Subject)
		}
		if i.path == "records" && in.Op == "records" && i.key != nil && i.key.State != "active" {
			return []string{}, nil
		}
		if i.inspected.permissions == nil {
			return nil, errors.New("missing inspection context")
		}
		switch i.path {
		case "configuredAccess":
			if in.Op == "protection" && in.Key != "" {
				return i.protections[in.Key], nil
			}
			if in.Op == "sets" {
				names := i.inspected.permissions.PermissionSets()
				sets := make([]any, 0, len(names))
				i.protections = make(map[string]any, len(names))
				for _, name := range names {
					set, err := permissionsets.StoredSet(ctx, i.db, i.authz, name)
					if err != nil {
						return nil, err
					}
					i.protections[name] = set.Protection
					sets = append(sets, set)
				}
				return sets, nil
			}
			if in.Op == "sources" {
				return permissionsets.SetSources(ctx, i.db, i.holders)
			}
		case "decide", "batchDecide":
			if in.Op == "authorize" && i.checks < 100 && (i.path == "batchDecide" || i.checks == 0) {
				i.checks++
				result, err := i.decision(ctx, i.inspected, in.Check, i.catalog)
				result.Checks = nil
				return result, err
			}
		case "records":
			if in.Op == "records" && len(in.IDs) <= 100 && i.checks == 0 {
				i.checks++
				return i.reachedRecords(ctx, i.inspected, in.Check, in.Scope, in.IDs)
			}
		}
	}
	return nil, errors.New("unexpected inspection operation")
}
