package apikeys

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/permissionsets"
)

const PackageName = "@nocobase/app-plugin-api-keys"

var operations = map[string]string{
	"GET /apiKeys/rules":                         "rules.read",
	"GET /apiKeys/members":                       "members.list",
	"DELETE /apiKeys/members/:keyId":             "members.revoke",
	"PATCH /apiKeys/rules":                       "rules.update",
	"POST /apiKeys":                              "create",
	"GET /apiKeys/:keyId/catalog":                "catalog",
	"GET /apiKeys/:keyId":                        "detail",
	"GET /apiKeys/grantable":                     "grantable",
	"GET /apiKeys":                               "list",
	"GET /apiKeys/objects/:business":             "objects",
	"GET /apiKeys/scopeObjects/:group":           "scopeObjects",
	"GET /apiKeys/scopeOptions":                  "scopeOptions",
	"GET /apiKeys/scopeRecords":                  "scopeRecords",
	"DELETE /apiKeys/:keyId":                     "revoke",
	"POST /apiKeys/:keyId/rotate":                "rotate",
	"POST /systemApiKeys":                        "system.create",
	"DELETE /systemApiKeys/:identityId":          "system.remove",
	"POST /systemApiKeys/:identityId/disable":    "system.disable",
	"POST /systemApiKeys/:identityId/enable":     "system.enable",
	"GET /systemApiKeys/:identityId":             "system.get",
	"GET /systemApiKeys/:identityId/events":      "system.events",
	"GET /systemApiKeys":                         "system.list",
	"POST /systemApiKeys/:identityId/rotate":     "system.rotate",
	"PUT /systemApiKeys/:identityId/permissions": "system.setPermissions",
	"PATCH /systemApiKeys/:identityId":           "system.update",
}

type Binding struct {
	Service      *Service
	ResolveKey   func(*http.Request) (*Credential, error)
	Principal    func(*http.Request) (authorization.Principal, error)
	Organization bool
}

func (b *Binding) Settings() map[string]any {
	opts := map[string]any{}
	for _, k := range []string{"keyAdministrationRoutes", "systemApiKeyRoutes", "inboxChannel"} {
		v := b.Service.config.Setting("apiKeys." + k).Value
		if v != nil {
			opts[k] = v
		}
	}
	return map[string]any{"apiKeys": opts}
}
func (b *Binding) InboxChannel() string {
	if v, ok := b.Service.config.Setting("apiKeys.inboxChannel").Value.(string); ok && v != "" {
		return v
	}
	return "inbox"
}
func (b *Binding) Routes() map[string]string {
	routes := make(map[string]string, len(operations))
	for key, op := range operations {
		if b != nil && ((strings.HasPrefix(op, "rules.") || strings.HasPrefix(op, "members.")) && b.Service.routeDisabled("keyAdministrationRoutes") || strings.HasPrefix(op, "system.") && b.Service.routeDisabled("systemApiKeyRoutes")) {
			continue
		}
		routes[key] = op
	}
	return routes
}

type Invocation struct {
	binding  *Binding
	who      *actor
	op, id   string
	consumed bool
	issued   *issuedView
	grants   []grantableResource
}

func (b *Binding) Open(r *http.Request, method, path string) (*Invocation, error) {
	op := operations[method+" "+path]
	if op == "" {
		return nil, errKeyOperation
	}
	check := personalCreate
	if strings.Contains(op, ".") {
		check = settingsManage
		if method == http.MethodGet {
			check = settingsRead
		}
	}
	credential, err := b.ResolveKey(r)
	if err != nil {
		return nil, err
	}
	who, err := b.Service.authorize(r, b.Principal, check, credential)
	if err != nil {
		return nil, err
	}
	id := r.PathValue("keyId")
	if strings.HasPrefix(op, "system.") {
		id = r.PathValue("identityId")
	}
	return &Invocation{binding: b, who: who, op: op, id: id}, nil
}
func (c *Invocation) UserID() string                          { return c.who.principal.ID }
func (c *Invocation) Permissions() *authorization.Permissions { return c.who.permissions }
func (c *Invocation) Issues() bool {
	return c.op == "create" || c.op == "rotate" || c.op == "system.create" || c.op == "system.rotate"
}

// The script receives only the public view. Attach the secret once, to the
// successful response of the request that actually issued it.
func (c *Invocation) Complete(status int, body *string) error {
	if c.issued == nil {
		if c.Issues() && status >= 200 && status < 300 {
			return errKeyOperation
		}
		return nil
	}
	issued := c.issued
	c.issued = nil
	if body == nil || status != 200 && status != 201 {
		return errKeyOperation
	}
	var result struct{ Data struct{ Key json.RawMessage } }
	if json.Unmarshal([]byte(*body), &result) != nil || len(result.Data.Key) == 0 {
		return errKeyOperation
	}
	data, err := json.Marshal(map[string]any{"data": issued})
	if err != nil {
		return err
	}
	*body = string(data)
	return nil
}

var errKeyOperation = errors.New("invalid API key operation")

func (c *Invocation) Call(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	s := c.binding.Service
	if method == "apiKeys.settings.read" && (c.op == "rules.read" || c.op == "rules.update" || c.op == "grantable" || c.op == "list" || c.op == "scopeOptions" || c.op == "create") {
		return s.RulesCall(ctx, c.who.principal.ID, method, raw)
	}
	if method == "apiKeys.settings.update" && c.op == "rules.update" && !c.consumed {
		c.consumed = true
		return s.RulesCall(ctx, c.who.principal.ID, method, raw)
	}
	if method != "apiKeys.operation" {
		return nil, errKeyOperation
	}
	var req struct {
		Op    string
		Input json.RawMessage
	}
	if json.Unmarshal(raw, &req) != nil {
		return nil, errKeyOperation
	}
	result, err := c.operation(ctx, req.Op, req.Input)
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil {
			return json.Marshal(apierror.Body{Error: problem.Payload("")})
		}
		return nil, errors.New("API key operation failed")
	}
	if issued, ok := result.(issuedView); ok {
		if !c.Issues() || c.issued != nil || issued.Secret == "" {
			return nil, errKeyOperation
		}
		c.issued = &issued
		result = map[string]any{"key": issued.Key}
	}
	return json.Marshal(map[string]any{"data": result})
}
func (c *Invocation) Catalog(ctx context.Context) (map[string]any, error) {
	if c.op != "catalog" {
		return nil, errKeyOperation
	}
	s := c.binding.Service
	return permissionsets.Options(ctx, s.db, s.acl, c.who.permissions, false, c.binding.Organization)
}

func (c *Invocation) operation(ctx context.Context, op string, in json.RawMessage) (any, error) {
	s := c.binding.Service
	who := c.who
	switch op {
	case "snapshot":
		if c.op != "detail" && c.op != "catalog" && c.op != "grantable" {
			return nil, errKeyOperation
		}
		return who.permissions.Snapshot(ctx)
	case "grantable":
		if c.op != "grantable" {
			return nil, errKeyOperation
		}
		if c.grants == nil {
			var err error
			c.grants, err = s.grantable(ctx, who.permissions, nil)
			if err != nil {
				return nil, err
			}
		}
		return c.grants, nil
	case "rows":
		if c.op != "detail" && c.op != "catalog" && c.op != "list" {
			return nil, errKeyOperation
		}
		return s.personalRows(ctx, who, c.id)
	}
	if c.consumed || op != c.op {
		return nil, errKeyOperation
	}
	c.consumed = true
	switch op {

	case "scopeRecords":
		var query struct {
			Resource, Action, Scope, Search string
			IDs                             []string
			Page                            int
		}
		if json.Unmarshal(in, &query) != nil {
			return nil, errKeyOperation
		}
		if query.Page == 0 {
			query.Page = 1
		}
		records, more, err := s.pickRecords(ctx, who, query.Resource, query.Action, query.Scope, query.Search, query.IDs, query.Page)
		return map[string]any{"records": records, "hasMore": more}, err
	case "members.list", "members.revoke", "create", "rotate", "revoke":
		return s.personalOperation(ctx, who, op, c.id, in)
	default:
		if name, ok := strings.CutPrefix(op, "system."); ok {
			return s.systemOperation(ctx, who, name, c.id, in)
		}
	}
	return nil, errKeyOperation
}
