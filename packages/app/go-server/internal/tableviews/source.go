// Package tableviews implements registered tables' personal settings and shared defaults.
package tableviews

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"

	"nocobase.local/server/internal/authorization"
)

const PackageName = "@nocobase/app-plugin-table-views"

// TableSource declares the logical fields a table permits in filters and sorts.
type TableSource struct {
	Key    string                      `json:"key"`
	Fields map[string]TableSourceField `json:"fields"`
}

type TableSourceField struct {
	Type   string   `json:"type"`
	Filter []string `json:"filter,omitempty"`
	Sort   bool     `json:"sort,omitempty"`
	Values []string `json:"values,omitempty"`
}

// Reader carries the permission ceiling for the current request, including scoped credentials.
type Reader struct {
	UserID      string
	Permissions *authorization.Permissions
}

type Access struct {
	CanRead      func(context.Context, Reader) error
	CanCustomize func(context.Context, Reader) (bool, error)
	CanPublish   func(context.Context, Reader) (bool, error)
}

type registeredSource struct {
	source TableSource
	access Access
}

// Registry is application-local. Its zero value is ready to use.
type Registry struct {
	mu      sync.RWMutex
	sources map[string]*registeredSource
}

var tableKeyPattern = regexp.MustCompile(`^[a-z][a-zA-Z0-9-]*(\.[a-zA-Z][a-zA-Z0-9-]*)+$`)

// Register copies a source and returns a function that unregisters that particular registration.
func (r *Registry) Register(source TableSource, access Access) (func(), error) {
	if len(source.Key) > 128 || !tableKeyPattern.MatchString(source.Key) {
		return nil, fmt.Errorf("table key %q must look like <area>.<table>", source.Key)
	}
	if access.CanRead == nil || access.CanCustomize == nil || access.CanPublish == nil {
		return nil, fmt.Errorf("table %q requires read, customize and publish checks", source.Key)
	}
	source.Fields = maps.Clone(source.Fields)
	for name, field := range source.Fields {
		allowed, known := operatorsByType[field.Type]
		if !known {
			return nil, fmt.Errorf("field %q of table %q: unknown type %q", name, source.Key, field.Type)
		}
		for _, op := range field.Filter {
			if !slices.Contains(allowed, op) {
				return nil, fmt.Errorf("field %q of table %q (%s) cannot use %q", name, source.Key, field.Type, op)
			}
		}
		if field.Type == "enum" && len(field.Values) == 0 {
			return nil, fmt.Errorf("enum field %q of table %q needs its values", name, source.Key)
		}
		field.Filter, field.Values = slices.Clone(field.Filter), slices.Clone(field.Values)
		source.Fields[name] = field
	}
	entry := &registeredSource{source: source, access: access}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sources[source.Key] != nil {
		return nil, fmt.Errorf("table %q is already registered", source.Key)
	}
	if r.sources == nil {
		r.sources = make(map[string]*registeredSource)
	}
	r.sources[source.Key] = entry
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sources[source.Key] == entry {
			delete(r.sources, source.Key)
		}
	}, nil
}

func (r *Registry) get(key string) *registeredSource {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sources[key]
}

// RegisterTableViewPermissions declares the two optional stock operations without granting them.
func RegisterTableViewPermissions(acl *authorization.Service) error {
	return RegisterTableViewPermissionsIn(acl, "business", "tableViews", authorization.Label{Key: "tableViews.permissions.section", Namespace: PackageName})
}

func RegisterTableViewPermissionsIn(acl *authorization.Service, section, subsection string, title authorization.Label) error {
	label := func(key string) authorization.Label {
		return authorization.Label{Key: "tableViews.permissions." + key, Namespace: PackageName}
	}
	for _, action := range []string{"customize", "publish"} {
		if err := acl.Register(authorization.ActionAccess("tableViews", action), authorization.ActionOptions{
			Section:             section,
			Subsection:          subsection,
			SubsectionTitle:     title,
			Surface:             "app",
			ResourceTitle:       label("title"),
			ResourceDescription: label("description"),
			Title:               label(action),
			Sensitive:           action == "publish",
			CredentialAllowed:   true,
			Aliases:             []authorization.Check{{Resource: authorization.Resource{Type: "tableViews", ID: "tableViews"}, Action: action}},
		}); err != nil {
			return err
		}
	}
	return nil
}

// OperationAccess uses the table's own list check and defaults the two write checks to the stock operations.
func OperationAccess(read, customize, publish authorization.Check) Access {
	if customize == (authorization.Check{}) {
		customize = authorization.ActionAccess("tableViews", "customize")
	}
	if publish == (authorization.Check{}) {
		publish = authorization.ActionAccess("tableViews", "publish")
	}
	can := func(ctx context.Context, reader Reader, check authorization.Check) bool {
		effect := reader.Permissions.Authorize(ctx, check).Effect
		return effect == authorization.Permit || effect == authorization.Conditional
	}
	return Access{
		CanRead: func(ctx context.Context, r Reader) error {
			if can(ctx, r, read) {
				return nil
			}
			return r.Permissions.Require(ctx, read)
		},
		CanCustomize: func(ctx context.Context, r Reader) (bool, error) { return can(ctx, r, customize), nil },
		CanPublish:   func(ctx context.Context, r Reader) (bool, error) { return can(ctx, r, publish), nil },
	}
}
