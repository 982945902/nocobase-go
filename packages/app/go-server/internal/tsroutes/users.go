package tsroutes

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/users"
)

//go:embed users.js
var usersModule string

//go:embed users_accounts.js
var usersAccountsModule string

//go:embed users_roles.js
var usersRolesModule string

//go:embed users_preferences.js
var usersPreferencesModule string

//go:embed users_invitations.js
var usersInvitationsModule string

func validateUsersRoutes(spec manifest, o Options) error {
	if !o.InspectSubscriptions && (o.Users == nil || o.Authorization == nil || o.Authorization.Service == nil) {
		return errors.New("missing users binding")
	}
	if len(spec.Resources) != 1 || len(spec.Records) != 3 {
		return errors.New("unexpected users authorization manifest")
	}
	var resource struct {
		ID, Collection string
		Actions        map[string]json.RawMessage
	}
	if json.Unmarshal(spec.Resources[0], &resource) != nil || resource.ID != "users" || resource.Collection != "user" || len(resource.Actions) != 10 {
		return errors.New("invalid users resource")
	}
	for _, name := range []string{"view", "create", "edit", "assignRole", "invite", "disable", "enable", "delete", "revokeSessions", "resetPassword"} {
		if resource.Actions[name] == nil {
			return fmt.Errorf("missing users action %s", name)
		}
	}
	seen := make(map[string]bool, users.RouteCount())
	for _, r := range spec.Routes {
		op := users.Operation(r.Method, r.Path)
		key := r.Method + " " + r.Path
		auth := op != "accept" && op != "lookup"
		managed := auth && op != "preferences"
		if op == "" || seen[key] || r.Auth != auth || r.Authz != managed || r.ScopedKeys != managed || r.Scope != "api" || r.StandaloneAuth || r.Repository != nil {
			return fmt.Errorf("invalid users route: %s", key)
		}
		seen[key] = true
	}
	if len(seen) != users.RouteCount() {
		return errors.New("incomplete users routes")
	}
	return nil
}

type usersAudit struct {
	OperationName             struct{ NS, Key, DefaultValue string }
	Resource, Collection, Key string
	Redact                    audit.RedactRules
	Disabled                  bool
}

func (a *usersAudit) wrap(next http.Handler) http.Handler {
	if a.Disabled {
		return next
	}
	target := func(r *http.Request) audit.Targets {
		var key any
		if id := r.PathValue(a.Key); id != "" {
			key = id
		}
		return audit.Targets{Targets: []audit.Target{{Collection: a.Collection, Key: key}}}
	}
	return audit.DescribeAudit(audit.RouteOptions{OperationName: a.OperationName.DefaultValue, OperationNameI18n: &audit.Translation{Namespace: a.OperationName.NS, Key: a.OperationName.Key}, Resource: a.Resource, Redact: a.Redact, Target: target, ResolveTargets: func(res audit.ExecutionResult, r *http.Request) audit.Targets {
		out := target(r)
		if out.Targets[0].Key != nil {
			return out
		}
		if a.Collection == "user" {
			out.Targets[0].Key = audit.RecordKey(res.Response, "data", "id")
			return out
		}
		data, _ := res.Response.(map[string]any)
		items, _ := data["data"].([]any)
		var targets audit.Targets
		for _, item := range items {
			if id := audit.RecordKey(item, "invitationId"); id != nil {
				targets.Targets = append(targets.Targets, audit.Target{Collection: a.Collection, Key: id})
			}
		}
		return targets
	}}, next.ServeHTTP)
}

type usersKey struct{}
type usersRequest struct {
	in       *users.Invocation
	invoke   invokeScript
	released bool
}

func usersCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	req, _ := ctx.Value(usersKey{}).(*usersRequest)
	if req == nil {
		return nil, errors.New("missing users request")
	}
	data, err := req.in.Call(ctx, strings.TrimPrefix(method, "users."), payload)
	if err != nil {
		if problem := apierror.Recognize(err); problem != nil {
			return json.Marshal(map[string]any{"problem": problem.Payload("")})
		}
		return nil, err
	}
	return json.Marshal(map[string]any{"data": data})
}
func (req *usersRequest) execute(ctx context.Context, payload json.RawMessage) (json.RawMessage, error) {
	if err := req.in.Start(ctx); err != nil {
		return nil, err
	}
	out, err := req.invoke(ctx, payload)
	id := req.in.Pending()
	if err != nil || id == "" {
		return out, err
	}
	saved, err := req.in.Begin()
	resume, _ := json.Marshal(map[string]any{"usersResume": map[string]any{"id": id, "replayed": saved != nil, "saved": saved, "failed": err != nil}})
	if err != nil {
		_, _ = req.invoke(context.WithoutCancel(ctx), resume)
		return nil, err
	}
	return req.invoke(ctx, resume)
}
func (req *usersRequest) release(ctx context.Context, committed bool) error {
	if req.released || req.in.Callbacks() == "" {
		return nil
	}
	req.released = true
	payload, _ := json.Marshal(map[string]any{"usersComplete": map[string]any{"id": req.in.Callbacks(), "committed": committed}})
	out, err := req.invoke(context.WithoutCancel(ctx), payload)
	if err != nil {
		return err
	}
	_, err = serviceResult(out)
	return err
}
func (req *usersRequest) close(ctx context.Context) { req.in.Close(); _ = req.release(ctx, false) }
func (req *usersRequest) finish(ctx context.Context, reply *response) error {
	if reply.Status >= 300 {
		return nil
	}
	if reply.Binary != nil || reply.Status != http.StatusNoContent && (reply.Body == nil || !json.Valid([]byte(*reply.Body))) {
		return errors.New("invalid user response")
	}
	if err := req.in.Finish(ctx, reply.Body); err != nil {
		return err
	}
	return req.release(ctx, true)
}
