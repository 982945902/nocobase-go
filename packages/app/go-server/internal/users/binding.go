package users

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/submission"
)

const PackageName = "@nocobase/app-plugin-users"

var operations = map[string]string{
	"POST /users/invitations/accept":               "accept",
	"POST /users/invitations":                      "invite",
	"GET /users/invitations":                       "listInvitations",
	"POST /users/invitations/lookup":               "lookup",
	"POST /users/invitations/:invitationId/resend": "resend",
	"DELETE /users/invitations/:invitationId":      "revoke",
	"GET /users/me/preferences":                    "preferences",
	"DELETE /users/me/preferences/:key":            "preferences",
	"PUT /users/me/preferences/:key":               "preferences",
	"PATCH /users/me/preferences":                  "preferences",
	"GET /users/scopes/candidates":                 "scopes",
	"POST /users/scopes/resolve":                   "scopes",
	"GET /users/scopes/types":                      "scopes",
	"POST /users":                                  "create",
	"DELETE /users/:userId":                        "delete",
	"POST /users/:userId/disable":                  "disable",
	"POST /users/:userId/enable":                   "enable",
	"GET /users/:userId":                           "view",
	"GET /users":                                   "view",
	"GET /users/options":                           "view",
	"PUT /users/:userId/roleScopes/:scope":         "assignRole",
	"POST /users/:userId/resetPassword":            "resetPassword",
	"POST /users/:userId/revokeSessions":           "revokeSessions",
	"PATCH /users/:userId":                         "edit",
}

func Operation(method, path string) string { return operations[method+" "+path] }
func RouteCount() int                      { return len(operations) }

type Binding struct{ h *handler }

func NewBinding(db *sql.DB, principal func(*http.Request) (authorization.Principal, error), acl *authorization.Service, options Options) *Binding {
	return &Binding{h: &handler{db: db, postgres: true, principal: principal, authz: acl, options: options}}
}
func (b *Binding) Departments() bool { return b.h.options.Departments != nil }

type Invocation struct {
	h                                   *handler
	r                                   *http.Request
	w                                   http.ResponseWriter
	tx                                  *sql.Tx
	actor, action, target, password     string
	policies                            map[string]authorization.RecordPolicy
	created, disconnect                 string
	invite                              *invitationState
	preferences                         *preferenceState
	permissions                         *authorization.Permissions
	ctx                                 context.Context
	pending, receipt, callbacks         string
	input                               map[string]any
	result                              json.RawMessage
	replay, done, committed, credential bool
	notify                              []string
}

func (b *Binding) Open(w http.ResponseWriter, r *http.Request, action string) (*Invocation, error) {
	h := b.h
	in := &Invocation{h: h, w: w, r: r, action: action, target: r.PathValue("userId"), policies: make(map[string]authorization.RecordPolicy)}
	switch action {
	case "lookup":
		return in, nil
	case "preferences", "accept":
		if err := h.rejectCredential(r); err != nil {
			return nil, err
		}
		actor, err := h.signedIn(r)
		if err != nil {
			if action == "accept" && apierror.ToError(err).HTTPStatus() == http.StatusUnauthorized {
				return in, nil
			}
			return nil, err
		}
		in.actor = actor.ID
		return in, nil
	case "":
		return nil, errors.New("invalid users route")
	}
	p, err := h.credential(r)
	if err != nil {
		return nil, err
	}
	in.credential = p != nil
	if p == nil {
		actor, err := h.signedIn(r)
		if err != nil {
			return nil, err
		}
		p, err = h.authz.Resolve(r.Context(), actor)
		if err != nil {
			return nil, err
		}
	}
	in.actor = p.Principal().ID
	in.permissions = p
	can := func(a string) bool { return p.Can(r.Context(), authorization.ActionAccess("users", a)) }
	switch action {
	case "listInvitations", "resend", "revoke":
		action = "invite"
	case "scopes":
		action = "view"
	case "edit":
		if can("assignRole") {
			return in, nil
		}
	case "create":
		if !can("assignRole") {
			return nil, userActionDenied()
		}
	}
	if !can(action) {
		return nil, userActionDenied()
	}
	return in, nil
}
func (in *Invocation) Identity() (string, *authorization.Permissions) {
	return in.actor, in.permissions
}
func (in *Invocation) Protect(body []byte) ([]byte, error) {
	if in.action == "lookup" || in.action == "accept" {
		var err error
		body, err = in.ProtectInvitation(body)
		if err != nil {
			return nil, err
		}
	}
	if in.action != "accept" && in.action != "create" && in.action != "resetPassword" {
		return body, nil
	}
	var fields map[string]json.RawMessage
	if len(body) == 0 {
		return body, nil
	}
	if json.Unmarshal(body, &fields) != nil {
		return nil, apierror.NewHTTP(400, "Malformed JSON in request body")
	}
	if raw, ok := fields["password"]; ok && len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &in.password); err != nil {
			return nil, err
		}
		if in.action != "accept" {
			in.password = strings.TrimSpace(in.password)
		}
		fields["password"], _ = json.Marshal(strings.Repeat("x", stringLength(in.password)))
		return json.Marshal(fields)
	}
	return body, nil
}
func (in *Invocation) needsReceipt() bool {
	switch in.action {
	case "create", "edit", "delete", "enable", "disable", "resetPassword", "revokeSessions", "assignRole":
		return true
	}
	return false
}
func (b *Binding) Settings() map[string]any {
	return map[string]any{"app": map[string]any{"publicOrigin": b.h.options.PublicOrigin}, "config": map[string]any{"store": map[string]any{"type": "database"}}, "i18n": map[string]any{"defaultLocale": b.h.options.DefaultLocale}}
}
func (in *Invocation) Start(ctx context.Context) error {
	in.ctx = ctx
	if in.needsReceipt() {
		return nil
	}
	readOnly := in.r.Method == http.MethodGet || in.action == "lookup" || in.action == "scopes"
	opts := &sql.TxOptions{ReadOnly: readOnly}
	if readOnly {
		opts.Isolation = sql.LevelRepeatableRead
	}
	var err error
	in.tx, err = in.h.db.BeginTx(ctx, opts)
	if err == nil && in.action == "accept" {
		err = in.lockRoleRoot(ctx)
	}
	return err
}
func (in *Invocation) Close() {
	if in.tx != nil {
		in.tx.Rollback()
	}
}
func (in *Invocation) Pending() string   { return in.pending }
func (in *Invocation) Callbacks() string { return in.callbacks }
func (in *Invocation) Begin() (json.RawMessage, error) {
	in.pending = ""
	key := in.r.Header.Get("Idempotency-Key")
	principal, operation := in.operation()
	if err := commitPassword(in.input, key, principal, operation); err != nil {
		return nil, err
	}
	tx, id, saved, err := submission.Begin(in.ctx, in.h.db, key, principal, operation, in.input)
	in.input = nil
	if err != nil {
		return nil, err
	}
	in.tx, in.receipt = tx, id
	if tx == nil {
		in.replay = true
		in.tx, err = in.h.db.BeginTx(in.ctx, &sql.TxOptions{ReadOnly: true})
		return saved, err
	}
	err = in.lockRoleRoot(in.ctx)
	return nil, err
}
func (in *Invocation) operation() (string, string) {
	return in.h.options.AppName + ":" + in.actor, in.r.Method + " " + strings.TrimRight(in.h.options.PublicBasePath, "/") + in.r.URL.EscapedPath()
}
func (in *Invocation) Finish(ctx context.Context, body *string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if in.tx == nil || in.needsReceipt() && (!in.replay && (!in.done || in.receipt == "")) {
		return errors.New("incomplete user transaction")
	}
	var err error
	if in.receipt != "" {
		err = submission.Complete(ctx, in.tx, in.receipt, in.result)
	} else {
		err = in.tx.Commit()
	}
	if err != nil {
		return err
	}
	in.committed = true
	if in.disconnect != "" && in.h.options.DisconnectUser != nil {
		in.h.options.DisconnectUser(in.disconnect)
	}
	for _, id := range in.notify {
		in.h.authz.NotifyUserPermissionsChanged(id)
	}
	if in.preferences != nil {
		if err := in.FinishPreferences(); err != nil {
			return err
		}
	}
	if body != nil && (in.action == "invite" || in.action == "resend") {
		*body, err = in.RevealInvitations(*body)
	}
	return err
}
func (in *Invocation) Directory(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	d := in.h.options.Departments
	if in.action != "scopes" || d == nil {
		return nil, userActionDenied()
	}
	var q struct {
		IDs                []string
		IncludeDescendants bool
		Levels             int
		Type               string
	}
	if json.Unmarshal(raw, &q) != nil || len(q.IDs) > 2000 {
		return nil, errors.New("invalid users directory request")
	}
	switch method {
	case "departmentsById":
		return d.DepartmentsByID(ctx, q.IDs)
	case "departmentsOf":
		return d.DepartmentsOf(ctx, q.IDs)
	case "leadersOf":
		return d.LeadersOf(ctx, q.IDs)
	case "membersOf":
		return d.MembersOf(ctx, q.IDs, q.IncludeDescendants)
	case "superiorsOf":
		if len(q.IDs) == 1 {
			chain, err := d.SuperiorsOf(ctx, q.IDs[0], q.Levels, q.Type == "direct")
			return map[string]DepartmentSuperiors{q.IDs[0]: chain}, err
		}
	}
	return nil, errors.New("unsupported user directory method")
}
func (in *Invocation) Call(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	if in.pending != "" || in.committed && method != "notify" {
		return nil, errors.New("inactive user operation")
	}
	switch method {
	case "policy", "can":
		var check authorization.Check
		if in.permissions == nil || json.Unmarshal(raw, &check) != nil || check != authorization.ActionAccess("users", check.Action) {
			return nil, userActionDenied()
		}
		if method == "can" {
			return in.permissions.Can(ctx, check), nil
		}
		p, ok := in.policies[check.Action]
		if !ok {
			var err error
			p, err = in.permissions.Policy(ctx, check)
			if err != nil {
				return nil, err
			}
			in.policies[check.Action] = p
		}
		return p.All, nil
	case "principal":
		if in.permissions != nil && in.permissions.Principal().Type == authorization.UserPrincipal {
			p, _ := in.operation()
			return p, nil
		}
		return nil, nil
	case "begin":
		var args struct{ Input map[string]any }
		if !in.needsReceipt() || in.tx != nil || in.r.Header.Get("Idempotency-Key") == "" || json.Unmarshal(raw, &args) != nil {
			return nil, errors.New("invalid users receipt")
		}
		in.input = args.Input
		if in.action == "create" || in.action == "resetPassword" {
			if in.input == nil {
				return nil, errors.New("missing account input")
			}
			in.input["password"] = in.password
		}
		in.pending = uuid.NewString()
		return in.pending, nil
	case "notify":
		var subject authorization.Subject
		if json.Unmarshal(raw, &subject) != nil || subject.Type != "user" || subject.ID == "" || subject.ID != in.target && subject.ID != in.created && !(in.action == "accept" && subject.ID == in.actor) {
			return nil, userActionDenied()
		}
		if in.committed {
			in.h.authz.NotifyUserPermissionsChanged(subject.ID)
		} else {
			in.notify = append(in.notify, subject.ID)
		}
		return nil, nil
	case "callbacks":
		if in.callbacks == "" && in.tx != nil && !in.replay {
			in.callbacks = uuid.NewString()
			return in.callbacks, nil
		}
	case "result":
		var args struct{ Value json.RawMessage }
		if in.receipt != "" && !in.done && json.Unmarshal(raw, &args) == nil && len(args.Value) != 0 {
			in.result = args.Value
			in.done = true
			return nil, nil
		}
	case "sent":
		if (in.action == "invite" || in.action == "resend") && !in.done && in.tx != nil {
			if err := in.tx.Commit(); err != nil {
				return nil, err
			}
			in.done = true
			in.InvitationCommitted()
			var err error
			in.tx, err = in.h.db.BeginTx(in.ctx, nil)
			return nil, err
		}
	case "identity":
		if in.permissions != nil {
			return map[string]any{"principal": in.permissions.Principal(), "keyScope": in.credential}, nil
		}
	case "delivery":
		return in.action == "invite" || in.action == "resend", nil
	case "optional":
		return in.action == "accept", nil
	case "limit":
		return in.invite != nil && (in.action == "accept" || in.action == "lookup"), nil
	}
	if in.tx == nil {
		return nil, errors.New("missing users transaction")
	}
	capability, op, _ := strings.Cut(method, ".")
	switch capability {
	case "accounts":
		return in.Accounts(ctx, op, raw)
	case "roles":
		return in.Roles(ctx, op, raw)
	case "preferences":
		return in.Preferences(ctx, op, raw)
	case "invitation":
		return in.Invitations(ctx, op, raw)
	case "directory":
		return in.Directory(ctx, op, raw)
	}
	return nil, errors.New("unknown users operation")
}
