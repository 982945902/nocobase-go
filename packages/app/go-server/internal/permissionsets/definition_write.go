package permissionsets

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/submission"
)

type DefinitionWrite struct {
	h                                  *handler
	request                            *http.Request
	permissions                        *authorization.Permissions
	app, action, key, target, expected string
	body                               []byte
	input                              setInput
	title                              json.RawMessage
	tx                                 *sql.Tx
	receipt                            string
	replay, ready                      bool
	existing                           *permissionSet
	result                             json.RawMessage
	affected                           []authorization.Subject
	changed                            map[authorization.Subject]struct{}
}

func (reader *Reader) Definition(r *http.Request, app string, p *authorization.Permissions, body []byte) *DefinitionWrite {
	w := &DefinitionWrite{h: reader.h, request: r, app: app, permissions: p, body: body, key: r.PathValue("key")}
	switch r.Method {
	case http.MethodPost:
		w.action = "create"
	case http.MethodPatch:
		w.action = "edit"
	case http.MethodDelete:
		w.action = "delete"
	}
	return w
}

func (w *DefinitionWrite) Close() {
	if w.tx != nil {
		w.tx.Rollback()
	}
}

func (w *DefinitionWrite) prepare() error {
	if w.ready {
		return nil
	}
	w.target = w.key
	if w.action == "delete" {
		return nil
	}
	if err := strict(w.body, &w.input); err != nil {
		return err
	}
	var err error
	if w.action == "create" || len(w.input.Key) > 0 {
		if w.target, err = nonempty(w.input.Key, "key"); err != nil {
			return err
		}
	}
	if len(w.input.ExpectedRevision) > 0 {
		if w.expected, err = nonempty(w.input.ExpectedRevision, "expectedRevision"); err != nil {
			return err
		}
	}
	w.title, err = titleInput(w.input.Title)
	if err != nil {
		return err
	}
	if w.title != nil || w.action == "create" {
		w.input.Title = w.title
	}
	w.ready = true
	return nil
}

func (w *DefinitionWrite) begin(ctx context.Context, input any) (any, error) {
	if w.tx != nil || w.replay {
		return nil, errors.New("duplicate role submission")
	}
	key := w.request.Header.Get("Idempotency-Key")
	if key == "" {
		return nil, fault(apierror.InvalidArgument, "OPERATION_KEY_REQUIRED", "Standard writes require an Idempotency-Key header.")
	}
	if w.permissions.IsCredential() {
		return nil, fault(apierror.PermissionDenied, "PRINCIPAL_REQUIRED", "An authenticated principal is required.")
	}

	tx, id, prior, err := submission.Begin(w.request.Context(), w.h.db, key, w.app+":"+w.permissions.Principal().ID, w.request.Method+" "+w.request.URL.EscapedPath(), input)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		if err := requireRole(w.request, w.permissions, "view"); err != nil {
			return nil, err
		}
		w.replay = true
		w.result = prior
		return map[string]any{"replay": true, "data": prior}, nil
	}
	w.tx, w.receipt = tx, id
	if w.key != "" {
		if err := w.h.lockSet(ctx, tx, w.key); err != nil {
			return nil, err
		}
		set, err := lookupSet(ctx, tx, w.key)
		if err == nil {
			w.existing = &set
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return map[string]bool{"replay": false}, nil
}

func (w *DefinitionWrite) save(ctx context.Context) (any, error) {
	var result any
	var err error
	switch w.action {
	case "create":
		p, err := w.h.protection(ctx, w.tx, w.target)
		if err != nil {
			return nil, err
		}
		if err = assertWritable(w.target, "create", p); err != nil {
			return nil, err
		}
		grants, err := w.h.grants(ctx, w.tx, w.input.Grants)
		if err != nil {
			return nil, err
		}
		set, err := w.h.insertSet(ctx, w.tx, permissionSet{Key: w.target, Revision: uuid.NewString(), Title: w.title, Grants: grants})
		if err != nil {
			return nil, err
		}
		result = set
	case "edit":
		if w.existing == nil {
			return nil, missing(w.key)
		}
		result, err = w.h.updateSet(ctx, w.tx, w.key, *w.existing, w.input, w.title, w.target, w.expected, &w.affected)
	case "delete":
		p, e := w.h.protection(ctx, w.tx, w.key)
		if e != nil {
			return nil, e
		}
		if e = assertWritable(w.key, "delete", p); e != nil {
			return nil, e
		}
		_, err = w.h.deleteSet(ctx, w.tx, w.key, &w.affected)
	}
	if err != nil {
		return nil, err
	}
	w.result, err = json.Marshal(result)
	if len(w.affected) > 0 {
		w.changed = make(map[authorization.Subject]struct{}, len(w.affected))
		for _, subject := range w.affected {
			w.changed[subject] = struct{}{}
		}
	}
	return result, err
}

func (w *DefinitionWrite) Call(ctx context.Context, input json.RawMessage) (any, error) {
	var in struct {
		Op, Key string
		Check   authorization.Check
		Subject authorization.Subject
		Input   json.RawMessage
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	if err := requireRole(w.request, w.permissions, w.action); err != nil {
		return nil, err
	}
	if err := w.prepare(); err != nil {
		return nil, err
	}
	var q queryer = w.h.db
	if w.tx != nil {
		q = w.tx
	}
	switch in.Op {
	case "protection":
		if in.Key == w.key || in.Key == w.target {
			return w.h.protection(ctx, q, in.Key)
		}
	case "action":
		if in.Check.Resource.Type == "resource" || in.Check.Resource.Type == "composite" {
			return w.resourceAction(in.Check), nil
		}
	case "selector":
		if selector, ok := builtinSelectors()[in.Key]; ok {
			return selector, nil
		}
		catalog, err := w.h.authz.RecordCollections(ctx)
		if err != nil {
			return nil, err
		}
		var applicable []string
		for _, name := range catalog.Names() {
			target, _ := catalog.Lookup(name)
			if w.h.authz.ValidateRecordAccess(target, in.Key, nil) == nil {
				applicable = append(applicable, name)
			}
		}
		if len(applicable) == 0 {
			return nil, nil
		}
		return map[string]any{"key": in.Key, "collections": applicable}, nil
	case "validate":
		if w.action == "create" || w.action == "edit" && w.tx != nil {
			var connection catalogueQuery = w.h.db
			if w.tx != nil {
				connection = w.tx
			}
			_, err := w.h.grants(ctx, connection, w.input.Grants)
			return nil, err
		}
	case "begin":
		var trusted any = w.input
		if w.action == "delete" {
			trusted = map[string]string{"key": w.key}
		}
		if !sameDefinition(in.Input, trusted) {
			return nil, errors.New("permission set receipt input mismatch")
		}
		return w.begin(ctx, trusted)
	}
	if w.tx == nil {
		return nil, errors.New("missing role transaction")
	}
	switch in.Op {
	case "get":
		if in.Key == w.key && w.key != "" {
			return w.existing, nil
		}
		if in.Key == w.target {
			set, err := lookupSet(ctx, w.tx, in.Key)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return set, err
		}
	case "assignments":
		if in.Key == w.key && w.key != "" && w.result == nil {
			return queryAssignments(ctx, w.tx, in.Key)
		}
	case "create", "update", "delete":
		if w.result == nil && ((in.Op == "create" && w.action == "create" && in.Key == w.target) || (in.Op == "update" && w.action == "edit" && in.Key == w.key) || (in.Op == "delete" && w.action == "delete" && in.Key == w.key)) {
			return w.save(ctx)
		}
	case "changed":
		if _, ok := w.changed[in.Subject]; ok {
			delete(w.changed, in.Subject)
			return nil, nil
		}
	}
	return nil, errors.New("unexpected permission set operation")
}

func sameDefinition(a, b any) bool {
	left, err := submission.Digest(a)
	if err != nil {
		return false
	}
	right, err := submission.Digest(b)
	return err == nil && left == right
}

func (w *DefinitionWrite) Finish(ctx context.Context, headers http.Header, status int, body *string) error {
	if status >= 400 {
		return nil
	}
	if len(w.result) == 0 || len(w.changed) > 0 {
		return errors.New("incomplete role submission")
	}
	if w.action == "delete" {
		if status != http.StatusNoContent || body != nil && *body != "" || string(w.result) != "null" {
			return errors.New("invalid permission set deletion response")
		}
	} else {
		want := http.StatusOK
		if w.action == "create" {
			want = http.StatusCreated
		}
		var output struct{ Data json.RawMessage }
		if status != want || body == nil || json.Unmarshal([]byte(*body), &output) != nil || !sameDefinition(output.Data, w.result) {
			return errors.New("permission set response mismatch")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.replay {
		if err := submission.Complete(ctx, w.tx, w.receipt, w.result); err != nil {
			return err
		}
		w.tx = nil
		if len(w.affected) > 0 {
			w.h.authz.NotifyPermissionsChanged(ctx, w.affected...)
		}
	}
	headers.Set("Idempotency-Replayed", strconv.FormatBool(w.replay))
	return nil
}

func (w *DefinitionWrite) resourceAction(check authorization.Check) any {
	options, ok := w.h.authz.LookupAction(check)
	if !ok {
		return nil
	}
	type scope struct {
		Key        string   `json:"key"`
		Collection string   `json:"collection"`
		Options    []string `json:"options"`
	}
	scopes := options.RecordScopes()
	result := make([]scope, 0, len(scopes))
	for _, s := range scopes {
		if s.Operation != "create" {
			result = append(result, scope{s.Key, s.Collection, s.RecordAccess})
		}
	}
	return result
}
