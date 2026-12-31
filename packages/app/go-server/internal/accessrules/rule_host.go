package accessrules

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/permissionsets"
	"nocobase.local/server/internal/sqlsyntax"
	"nocobase.local/server/internal/submission"
	"nocobase.local/server/internal/tsquery"
)

const prefix = "@nocobase/app-plugin-authz-"

func Resource(owner string) string {
	for _, k := range kinds {
		if owner == prefix+k.auditPlugin {
			return "authorization." + k.name
		}
	}
	return ""
}

func Table(owner string) string {
	for _, k := range kinds {
		if owner == prefix+k.auditPlugin {
			return k.auditCollection
		}
	}
	return ""
}

type Binding struct {
	handler
	query *tsquery.Adapter
}

func Bind(owner, app string, db *sql.DB, authz *authorization.Service, catalog *collection.Catalog, organization bool) (*Binding, error) {
	for _, k := range kinds {
		if owner != prefix+k.auditPlugin {
			continue
		}
		if db == nil || authz == nil || catalog == nil {
			return nil, errors.New("authorization rules require a database and permissions")
		}
		fields := []string{"key", "resourceType", "resourceId", "actions", "updatedAt"}
		grants := tsquery.Grants{}
		if k.assignments != "" {
			fields = append(fields, "title", "reason")
			id := strings.TrimSuffix(k.name, "s") + "Id"
			table := strings.TrimSuffix(k.auditCollection, "s") + "Assignments"
			grants[table] = tsquery.Grant{Select: []string{id, "subjectType", "subjectId"}, Insert: []string{"id", id, "subjectType", "subjectId", "createdAt"}, Delete: []string{id}}
		}
		read := []string{"key", "resourceType", "resourceId", "actions"}
		if k.assignments != "" {
			read = append(read, "id", "title", "reason")
		}
		grants[k.auditCollection] = tsquery.Grant{Select: read, Insert: append([]string{"id", "createdAt"}, fields...), Update: append(fields, "id"), Delete: []string{"id", "key"}}
		for table := range grants {
			if _, ok := catalog.Lookup(table); !ok {
				return nil, fmt.Errorf("missing authorization collection %s", table)
			}
		}
		return &Binding{handler{db: db, authz: authz, kind: k, app: app, organization: organization}, tsquery.New(db, sqlsyntax.PostgreSQL, catalog, grants)}, nil
	}
	return nil, fmt.Errorf("unknown rule plugin %s", owner)
}

func (b *Binding) action(method, path string) string {
	switch method {
	case http.MethodPost:
		if strings.HasSuffix(path, "/"+b.kind.name) {
			return "create"
		}
	case http.MethodPatch:
		return "edit"
	case http.MethodDelete:
		return "delete"
	}
	return "view"
}

func (b *Binding) Audit(method, path string, next http.Handler) http.Handler {
	if opts, ok := b.kind.auditOptions(b.action(method, path)); ok {
		return audit.DescribeAudit(opts, next.ServeHTTP)
	}
	return next
}

type Invocation struct {
	*Binding
	request
	actionName string
	tx         *sql.Tx
	receipt    string
	result     json.RawMessage
	replay     bool
	previous   rule
	catalog    *collection.Catalog
	failure    error
}

func (b *Binding) Open(r *http.Request, p *authorization.Permissions) (*Invocation, error) {
	p.SetAuditScope(r.Context())
	action := b.action(r.Method, strings.TrimSuffix(r.URL.Path, "/"))
	if err := p.Require(r.Context(), b.check(action)); err != nil {
		return nil, err
	}
	return &Invocation{Binding: b, request: request{r, p}, actionName: action}, nil
}

func (v *Invocation) Close() {
	if v.tx != nil {
		v.tx.Rollback()
	}
}

func (v *Invocation) Finish(ctx context.Context, w http.ResponseWriter, output json.RawMessage) error {
	if v.failure != nil {
		return v.failure
	}
	if v.tx == nil && !v.replay {
		return nil
	}
	var reply struct{ Response *struct{ Status int } }
	if err := json.Unmarshal(output, &reply); err != nil {
		return err
	}
	if reply.Response == nil || reply.Response.Status < 200 || reply.Response.Status >= 300 {
		return nil
	}
	if !v.replay {
		var next rule
		if err := json.Unmarshal(v.result, &next); err != nil {
			return err
		}
		if err := submission.Complete(ctx, v.tx, v.receipt, v.result); err != nil {
			return err
		}
		v.tx = nil
		v.authz.NotifyPermissionsChanged(ctx, v.kind.affected(v.previous, next)...)
	}
	w.Header().Set("Idempotency-Replayed", strconv.FormatBool(v.replay))
	return nil
}

func (v *Invocation) begin(ctx context.Context, input json.RawMessage) (any, error) {
	if v.actionName == "view" || v.tx != nil || v.replay {
		return nil, errors.New("unexpected rule submission")
	}
	key := v.Header.Get("Idempotency-Key")
	if key == "" {
		return nil, fault(apierror.InvalidArgument, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
	}
	if v.permissions.IsCredential() {
		return nil, fault(apierror.PermissionDenied, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
	}
	tx, id, prior, err := submission.Begin(v.Context(), v.db, key, v.app+":"+v.permissions.Principal().ID, v.Method+" "+v.URL.EscapedPath(), input)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		v.replay = true
		return map[string]any{"replay": true, "data": prior}, nil
	}
	v.tx, v.receipt = tx, id
	current := v.PathValue("key")
	if err := v.kind.lock(ctx, v.db, tx, current); err != nil {
		return nil, err
	}
	if current != "" && v.kind.assignments != "" {
		rows, err := v.kind.list(ctx, tx, &current)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			v.previous = rows[0]
		}
	}
	return map[string]bool{"replay": false}, nil
}

func (v *Invocation) Call(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error) {
	if v.failure != nil {
		return nil, v.failure
	}
	data, err := v.dispatch(ctx, method, input)
	if err != nil {
		v.failure = err
		return nil, errors.New("authorization operation failed")
	}
	return json.Marshal(data)
}

func (v *Invocation) dispatch(ctx context.Context, method string, input json.RawMessage) (any, error) {
	switch method {
	case "rules.begin":
		return v.begin(ctx, input)
	case "rules.result":
		if v.tx == nil || v.result != nil {
			return nil, errors.New("no active rule submission")
		}
		var reply struct{ Result json.RawMessage }
		if err := json.Unmarshal(input, &reply); err != nil {
			return nil, err
		}
		v.result = reply.Result
		return nil, nil
	case "rules.query":
		if v.tx != nil && v.result == nil {
			return v.query.ExecuteTx(ctx, v.tx, input)
		}
		var req struct{ Operation string }
		if json.Unmarshal(input, &req) != nil || req.Operation != "select" || v.actionName != "view" {
			return nil, errors.New("rule writes require an active receipt")
		}
		return v.query.Execute(ctx, input)
	case "rules.options":
		return permissionsets.Options(ctx, v.db, v.authz, v.permissions, true, v.organization)
	case "rules.records", "rules.subjects":
		var req struct {
			Page, PageSize int64
			Search         string
			IDs            []string
		}
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if req.IDs == nil && (req.Page < 1 || req.PageSize < 1 || req.PageSize > 100) {
			return nil, errors.New("invalid rule picker range")
		}
		var items any
		var total int64
		var err error
		if method == "rules.records" {
			if req.IDs != nil || v.PathValue("collection") == "" {
				return nil, errors.New("invalid record picker")
			}
			items, total, err = v.recordsPage(ctx, v.PathValue("collection"), req.Page, req.PageSize)
		} else {
			items, total, err = permissionsets.Directory(ctx, v.db, v.permissions, v.organization, v.PathValue("type"), req.Search, req.Page, req.PageSize, req.IDs)
		}
		return map[string]any{"items": items, "total": total}, err
	case "rules.people":
		if v.kind.name != "sharingRules" {
			return nil, errors.New("sharing only")
		}
		var q queryer = v.db
		if v.tx != nil {
			q = v.tx
		}
		rows, err := q.QueryContext(ctx, `SELECT id FROM "user" WHERE kind='person' AND deleted_at IS NULL AND id IN (SELECT value FROM jsonb_array_elements_text(CAST(? AS jsonb)->'ids'))`, string(input))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		ids := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	case "rules.model", "rules.fields":
		if v.catalog == nil {
			var err error
			v.catalog, err = v.authz.RecordCollections(ctx)
			if err != nil {
				return nil, err
			}
		}
		if method == "rules.model" {
			return v.model(input)
		}
		var field struct {
			Collection, Key string
			Params          json.RawMessage
		}
		if err := json.Unmarshal(input, &field); err != nil {
			return nil, err
		}
		target, ok := v.catalog.Lookup(field.Collection)
		if !ok {
			return nil, errors.New("unregistered rule collection")
		}
		if err := v.authz.ValidateRecordAccess(target, field.Key, field.Params); err != nil {
			return err.Error(), nil
		}
		return nil, nil
	}
	return nil, errors.New("unsupported rule capability")
}

func (v *Invocation) model(input json.RawMessage) (any, error) {
	var ref authorization.Resource
	if err := json.Unmarshal(input, &ref); err != nil {
		return nil, err
	}
	actions := map[string][]authorization.DataScope{}
	if ref.Type == "resource" || ref.Type == "composite" {
		for check, entry := range v.authz.RegisteredActions() {
			if check.Resource == ref {
				actions[check.Action] = entry.RecordScopes()
			}
		}
	}
	names := []string{}
	for _, name := range v.catalog.Names() {
		if v.authz.IsRuleCollection(name) {
			names = append(names, name)
		}
	}
	return map[string]any{"actions": actions, "collections": names, "selectors": v.authz.RegisteredRecordSelectors()}, nil
}
