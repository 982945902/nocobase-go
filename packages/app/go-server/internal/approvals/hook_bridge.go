package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/approvals/functions"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/collection"
	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/repoinput"
)

const maxHookRows = 200

// HookServices registers application-owned functions and external adapters.
// AuthorizeCollection must return the field and row scope of the exact
// operation. Invoke may only run registered functions or approved connections.
// For outbox and enqueue requests, the adapter must persist work with the
// supplied transaction and deliver it only after commit.
type HookServices interface {
	AuthorizeCollection(context.Context, HookRequest, *collection.Collection) (authorization.RecordPolicy, []string, error)
	Invoke(context.Context, HookRequest) (any, error)
}

// HookOutbox opts a trusted adapter into durable function delivery. Invoke
// stores the payload in the approval transaction. Delivery runs without it.
type HookOutbox interface {
	EffectName() string
	Deliver(context.Context, HookEffect, func(name string, args any, actor map[string]any) error) error
}

type HookEffect struct {
	IdempotencyKey string
	Attempt        int
	Payload        json.RawMessage
}

func (s *service) canEnqueue() bool {
	return s.outbox != nil || s.functions == nil && s.hookHost != nil
}

type HookRequest struct {
	ApprovalKey, DocumentID, RunID, ActorID string
	Event, Capability, Target, Operation    string
	Action, Outcome, IdempotencyKey         string
	Before                                  bool
	Input                                   map[string]any
	Transaction                             *sql.Tx
}

var hookDataName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type functionTransaction struct {
	*sql.Tx
	budget    hookBudget
	callbacks []func(context.Context, bool) error
}

type repositoryHookBridge struct {
	service  *service
	db       migration.Conn
	tx       *sql.Tx
	input    hookInput
	actor    viewer
	person   object
	catalog  *collection.Catalog
	document *document
	model    workflow
}

func newRepositoryHookBridge(s *service, db migration.Conn, input hookInput, doc *document, model workflow) *repositoryHookBridge {
	tx := approvalTx(db)
	return &repositoryHookBridge{service: s, db: db, tx: tx, input: input, actor: input.actor, catalog: input.actor.catalog, document: doc, model: model}
}

func (b *repositoryHookBridge) invoke(ctx context.Context, capability, target, method string, input object) (any, error) {
	switch capability {
	case "repository":
		value, err := b.withSavepoint(ctx, method, func() (any, error) {
			value, err := b.repository(ctx, target, method, input)
			if err != nil {
				return nil, err
			}
			var affected any = 1
			switch method {
			case "updateMany":
				affected = asObject(value)["updatedCount"]
			case "deleteMany":
				affected = asObject(value)["deletedCount"]
			case "createOne", "upsertOne":
			default:
				return value, nil
			}
			node := ""
			if parts := strings.Split(b.input.event, "."); len(parts) == 3 {
				node = parts[1]
			}
			audit := object{"event": b.input.event, "collection": target, "operation": method, "affectedRows": affected}
			return value, addEvent(ctx, b.db, b.input.run.ID, node, nil, b.actor.id, false, "hook_write", audit)
		})
		if err == nil || ctx.Err() != nil {
			return value, err
		}
		reason := "The database operation failed."
		var problem hookDataError
		if errors.As(err, &problem) {
			reason = string(problem)
		}
		return nil, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "HOOK_FAILED", Domain: "approvalFlows",
			Message: "The approval hook failed: " + reason, Metadata: object{"event": b.input.event, "kind": "data", "collection": target, "operation": method, "reason": reason}})
	case "writeBack":
		return b.withSavepoint(ctx, "writeBack", func() (any, error) { return b.writeBack(ctx, target, input) })
	case "setRefKey":
		value, found := input["value"]
		key, valid := value.(string)
		if b.input.before || !found || value != nil && (!valid || len([]rune(key)) > 255) {
			return nil, errors.New("invalid business reference")
		}
		return nil, nil
	case "log":
		level := map[string]slog.Level{"info": slog.LevelInfo, "warn": slog.LevelWarn, "error": slog.LevelError}
		priority, ok := level[target]
		if !ok || len(method) > 2000 {
			return nil, fmt.Errorf("invalid approval hook log entry")
		}
		slog.Log(ctx, priority, method, "approvalKey", b.document.Key, "documentId", b.document.ID, "event", b.input.event)
		return nil, nil
	case "external", "outbox", "function", "enqueue":
		if capability == "function" && b.service.functions != nil {
			call := functions.Call{Name: target, Actor: b.person, Before: b.input.before, IdempotencyKey: asString(input["idempotencyKey"]), Args: input["args"],
				Repository: func(ctx context.Context, collection, op string, options object) (any, error) {
					return b.withSavepoint(ctx, op, func() (any, error) { return b.repository(ctx, collection, op, options) })
				},
			}
			if pending, ok := unwrapApprovalConn(b.db).(*functionTransaction); ok && !call.Before {
				call.OnFinish = func(work func(context.Context, bool) error) { pending.callbacks = append(pending.callbacks, work) }
			}
			result, err := b.service.functions.Invoke(ctx, call)
			if err != nil {
				return nil, hookFailure(b.input.event, "function")
			}
			return result, nil
		}
		if capability == "enqueue" && !b.service.canEnqueue() {
			return nil, approvalError(apierror.PermissionDenied, "FEATURE_UNAVAILABLE", "Function delivery requires a registered adapter.")
		}
		if b.service.hookHost == nil {
			switch capability {
			case "function":
				return nil, hookFailure(b.input.event, "function")
			default:
				return nil, approvalError(apierror.PermissionDenied, "FEATURE_UNAVAILABLE", "External connections require a registered hook adapter.")
			}
		}
		if b.input.before && (capability == "outbox" || capability == "enqueue") {
			return nil, fmt.Errorf("interceptors may only read")
		}
		if (capability == "external" || capability == "outbox") && target == "main" {
			return nil, fmt.Errorf("use the main approval repository for the default connection")
		}
		request := b.request(capability, target, method)
		request.IdempotencyKey = asString(input["idempotencyKey"])
		delete(input, "idempotencyKey")
		request.Input = input
		if capability == "function" {
			value, err := b.service.hookHost.Invoke(ctx, request)
			if err != nil {
				return nil, hookFailure(b.input.event, "function")
			}
			return functions.Result{Value: value}, nil
		}
		if capability != "outbox" && capability != "enqueue" {
			return b.service.hookHost.Invoke(ctx, request)
		}
		if capability == "enqueue" {
			options := asObject(input["options"])
			if options == nil || allowKeys(options, "optional") != nil {
				return nil, hookFailure(b.input.event, "function")
			}
			if value, exists := options["optional"]; exists {
				if _, ok := value.(bool); !ok {
					return nil, hookFailure(b.input.event, "function")
				}
			}
			if b.service.functions != nil {
				_, err := b.service.functions.Invoke(ctx, functions.Call{Name: target, Async: true, ValidateOnly: true, Args: input["args"]})
				if err != nil {
					return nil, hookFailure(b.input.event, "function")
				}
			}
		}
		return b.withSavepoint(ctx, capability, func() (any, error) {
			result, err := b.service.hookHost.Invoke(ctx, request)
			if err != nil {
				if capability == "enqueue" {
					return nil, hookFailure(b.input.event, "function")
				}
				return nil, err
			}
			audit := object{"operation": capability}
			if capability == "outbox" {
				audit["connection"], audit["collection"], audit["method"] = target, method, input["method"]
			} else {
				audit["function"] = target
			}
			if b.input.run.ID != 0 {
				if err := addEvent(ctx, b.db, b.input.run.ID, "", nil, b.actor.id, b.input.system, "hook_outbox", audit); err != nil {
					return nil, err
				}
			}
			return result, nil
		})
	default:
		return nil, fmt.Errorf("unknown approval hook capability")
	}
}

func (b *repositoryHookBridge) withSavepoint(ctx context.Context, method string, action func() (any, error)) (any, error) {
	if slices.Contains([]string{"findOne", "findMany", "count", "exists"}, method) {
		return action()
	}
	if b.input.before || b.tx == nil {
		return nil, fmt.Errorf("interceptors may only read")
	}
	if _, err := b.tx.ExecContext(ctx, `SAVEPOINT approval_hook_repository`); err != nil {
		return nil, err
	}
	result, err := action()
	if err != nil {
		if _, rollback := b.tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT approval_hook_repository`); rollback != nil {
			return nil, errors.Join(err, rollback)
		}
	}
	if !approvalOracle(b.db) {
		if _, release := b.tx.ExecContext(ctx, `RELEASE SAVEPOINT approval_hook_repository`); release != nil {
			return nil, errors.Join(err, release)
		}
	}
	return result, err
}

type hookDataError string

func (e hookDataError) Error() string { return string(e) }

func hookReserved(name string) bool {
	lower := strings.ToLower(name)
	for _, prefix := range []string{"approvalflow", "approvalhook", "authorization", "apikey", "notification", "security", "config", "schedule", "agent", "ag_", "__"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return slices.Contains([]string{"user", "users", "account", "session", "verification", "passkey", "twofactor", "file", "files", "mailaccounts", "mailmessages"}, lower)
}

func (b *repositoryHookBridge) target(ctx context.Context, name string) (*collection.Collection, error) {
	if !hookDataName.MatchString(name) {
		return nil, hookDataError("Invalid repository arguments.")
	}
	if hookReserved(name) {
		return nil, hookDataError(name + ": This collection is reserved for internal use.")
	}
	if b.catalog == nil {
		if b.tx != nil {
			return nil, fmt.Errorf("the approval collection catalogue was not available before this operation")
		}
		catalog, err := b.service.approvalCatalog(ctx)
		if err != nil {
			return nil, err
		}
		b.catalog = catalog
	}
	target, ok := b.catalog.Lookup(name)
	if !ok {
		return nil, hookDataError("The collection does not exist.")
	}
	return target, nil
}

func (b *repositoryHookBridge) authorized(ctx context.Context, target *collection.Collection, operation string) (authorization.RecordPolicy, []string, error) {
	if b.service.hookHost != nil {
		policy, fields, err := b.service.hookHost.AuthorizeCollection(ctx, b.request("repository", target.Name, operation), target)
		if err != nil || policy.Collection != target.Name || policy.Operation != operation || len(fields) == 0 && operation != "delete" {
			return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook is missing a scoped collection operation")
		}
		for _, name := range fields {
			if target.Fields[name].Name == "" {
				return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook policy names an unavailable field")
			}
		}
		return policy, fields, nil
	}
	permissions := b.actor.permissions
	if permissions == nil {
		return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook has no authenticated collection context")
	}
	if permissions.IsUnrestricted() {
		fields := slices.Sorted(maps.Keys(target.Fields))
		return authorization.RecordPolicy{All: true, Collection: target.Name, Operation: operation}, fields, nil
	}
	check := authorization.ActionAccess(target.Name, operation)
	registered, exists := b.service.host.Authz.LookupAction(check)
	if !exists || registered.Collection != target.Name || registered.Operation != operation {
		return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook is missing a scoped collection operation")
	}
	policy, known := b.actor.scopes[check]
	if !known {
		if b.tx != nil {
			return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook is missing a scoped collection operation")
		}
		var err error
		policy, err = permissions.Policy(ctx, check)
		if err != nil {
			return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook is missing a scoped collection operation")
		}
	}
	// The host's RecordPolicy exposes row scope without a field grant. Do not infer permission to read or write data columns from it.
	if operation != "read" && operation != "delete" {
		return authorization.RecordPolicy{}, nil, fmt.Errorf("the hook requires an explicit data-field policy for this operation")
	}
	return policy, slices.Clone(target.PrimaryKey), nil
}

func (s *service) approvalCatalog(ctx context.Context) (*collection.Catalog, error) {
	s.catalogMu.Lock()
	defer s.catalogMu.Unlock()
	rows, err := s.db().QueryContext(ctx, `SELECT name,revision,CAST(updated_at AS text) FROM __nocobase_collection_metadata ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var stamp strings.Builder
	for rows.Next() {
		var name, updated string
		var revision int64
		if err := rows.Scan(&name, &revision, &updated); err != nil {
			rows.Close()
			return nil, err
		}
		fmt.Fprintf(&stamp, "%s\x00%d\x00%s\x00", name, revision, updated)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	current := sha(stamp.String())
	if s.catalogValue != nil && current == s.catalogVersion {
		return s.catalogValue, nil
	}
	catalog, err := s.host.Authz.RecordCollections(ctx)
	if err == nil {
		s.catalogVersion, s.catalogValue = current, catalog
	}
	return catalog, err
}
func (s *service) prepareApprovalData(ctx context.Context, v viewer, def version) (viewer, error) {
	needsCatalog := false
	for filename := range def.Files {
		if strings.HasPrefix(filename, "hooks/") && strings.HasSuffix(filename, ".ts") {
			needsCatalog = true
			break
		}
	}
	if !needsCatalog {
		model, err := def.model()
		if err != nil {
			return v, err
		}
		for _, field := range model.Fields {
			if target := asString(relationSource(field)["target"]); target != "" && target != "files" && target != "users" {
				needsCatalog = true
				break
			}
		}
	}
	if !needsCatalog {
		return v, nil
	}
	var err error
	v.catalog, err = s.approvalCatalog(ctx)
	if err != nil {
		return v, err
	}
	if v.permissions.IsUnrestricted() {
		return v, nil
	}
	v.scopes = make(map[authorization.Check]authorization.RecordPolicy)
	for _, target := range v.catalog.Names() {
		for _, operation := range []string{"read", "delete"} {
			check := authorization.ActionAccess(target, operation)
			options, exists := s.host.Authz.LookupAction(check)
			if exists && options.Collection == target && options.Operation == operation {
				if policy, err := v.permissions.Policy(ctx, check); err == nil {
					v.scopes[check] = policy
				}
			}
		}
	}
	return v, nil
}
func (b *repositoryHookBridge) request(capability, target, operation string) HookRequest {
	return HookRequest{ApprovalKey: b.document.Key, DocumentID: id(b.document.ID), RunID: id(b.input.run.ID), ActorID: b.actor.id, Event: b.input.event, Action: b.input.action, Outcome: b.input.outcome, Capability: capability, Target: target, Operation: operation, Before: b.input.before, Transaction: b.tx}
}
func hookScope(c *collection.Collection, policy authorization.RecordPolicy) (repoinput.Object, error) {
	if policy.All {
		return nil, nil
	}
	if len(c.PrimaryKey) != 1 {
		return nil, fmt.Errorf("scoped hook access requires a single primary field")
	}
	primary := c.PrimaryKey[0]
	items := []any{}
	if len(policy.IDs) != 0 {
		values := make([]any, len(policy.IDs))
		for i, key := range policy.IDs {
			values[i] = key
		}
		items = append(items, object{"kind": "condition", "path": []any{primary}, "operator": "$in", "value": values})
	} else {
		items = append(items, object{"kind": "condition", "path": []any{primary}, "operator": "$empty"}, object{"kind": "condition", "path": []any{primary}, "operator": "$notEmpty"})
	}
	return repoinput.NormalizeFilter(object{"kind": "filter", "version": 1, "collection": c.Name, "root": object{"kind": "group", "logic": "and", "items": items}}, c.Input(), nil)
}

func andHookFilter(a, b repoinput.Object, name string) repoinput.Object {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return object{"kind": "filter", "version": 1, "collection": name, "root": object{"kind": "group", "logic": "and", "items": []any{a["root"], b["root"]}}}
}

func scalarHookFilter(input any, allowed []string) (object, error) {
	if input == nil {
		return nil, nil
	}
	filter, ok := input.(object)
	if !ok || len(filter) == 0 {
		return nil, fmt.Errorf("a hook filter must be a nonempty object")
	}
	for name, value := range filter {
		if !slices.Contains(allowed, name) {
			return nil, fmt.Errorf("a hook filter names an unavailable field")
		}
		switch value.(type) {
		case string, float64, json.Number, bool, nil:
		default:
			return nil, fmt.Errorf("a hook filter must use scalar equality")
		}
	}
	return filter, nil
}

func hookSelect(fields []string, name string) object {
	items := make([]any, len(fields))
	for i, key := range fields {
		items[i] = key
	}
	return object{"kind": "select", "version": 1, "collection": name, "root": object{"kind": "selection", "fields": items}}
}

func hookSort(input any, allowed []string, name string) (object, error) {
	if input == nil {
		return nil, nil
	}
	list := asList(input)
	if len(list) == 0 {
		return nil, fmt.Errorf("a hook sort must be a nonempty list")
	}
	items := make([]any, 0, len(list))
	for _, raw := range list {
		option := asObject(raw)
		field := asString(option["field"])
		direction := asString(option["direction"])
		if direction == "" {
			direction = "asc"
		}
		if !slices.Contains(allowed, field) || direction != "asc" && direction != "desc" || allowKeys(option, "field", "direction") != nil {
			return nil, fmt.Errorf("a hook sort names an unavailable field or direction")
		}
		items = append(items, object{"kind": "field", "path": []any{field}, "direction": direction})
	}
	return object{"kind": "sort", "version": 1, "collection": name, "items": items}, nil
}

func (b *repositoryHookBridge) execute(ctx context.Context, target *collection.Collection, action repoinput.Action, options object, scope repoinput.Object) (any, error) {
	request, err := repoinput.Normalize(action, options, target.Input(), nil)
	if err != nil {
		return nil, err
	}
	request.Filter = andHookFilter(request.Filter, scope, target.Name)
	if b.tx == nil {
		return target.Execute(ctx, request)
	}
	result, err := target.ExecuteTx(ctx, b.tx, request, collection.MutationScope{Filter: scope})
	return result.Data, err
}

func (b *repositoryHookBridge) repository(ctx context.Context, name, method string, input object) (any, error) {
	target, err := b.target(ctx, name)
	if err != nil {
		return nil, err
	}
	switch method {
	case "findOne", "findMany", "count", "exists":
		return b.read(ctx, target, method, input)
	case "createOne", "updateMany", "deleteMany", "upsertOne":
		if b.input.before || b.tx == nil {
			return nil, fmt.Errorf("interceptors may only read")
		}
		return b.write(ctx, target, method, input)
	default:
		return nil, fmt.Errorf("unknown approval repository operation")
	}
}

func (b *repositoryHookBridge) read(ctx context.Context, target *collection.Collection, method string, input object) (any, error) {
	policy, fields, err := b.authorized(ctx, target, "read")
	if err != nil {
		return nil, err
	}
	scope, err := hookScope(target, policy)
	if err != nil {
		return nil, err
	}
	allowed := []string{"filter"}
	options := object{}
	filter, err := scalarHookFilter(input["filter"], fields)
	if err != nil {
		return nil, err
	}
	if filter != nil {
		options["filter"] = filter
	}
	if method == "findOne" || method == "findMany" {
		allowed = append(allowed, "fields", "sort")
		selected := fields
		if input["fields"] != nil {
			selected = stringsOf(input["fields"])
			if len(selected) == 0 || len(selected) != len(asList(input["fields"])) {
				return nil, fmt.Errorf("hook fields must be a nonempty list of column names")
			}
			for _, field := range selected {
				if !slices.Contains(fields, field) {
					return nil, fmt.Errorf("the hook cannot read this field")
				}
			}
		}
		options["select"] = hookSelect(selected, target.Name)
		sort, err := hookSort(input["sort"], fields, target.Name)
		if err != nil {
			return nil, err
		}
		if sort != nil {
			options["sort"] = sort
		}
		if method == "findOne" && filter == nil && sort == nil {
			return nil, hookDataError("findOne requires a filter or sort.")
		}
		if method == "findMany" {
			allowed = append(allowed, "limit")
			limit := asInt(input["limit"])
			if !validRevision(input["limit"]) || limit < 1 || limit > maxHookRows {
				return nil, hookDataError("Invalid repository arguments.")
			}
			options["limit"] = int64(limit)
		}
	}
	if err := allowKeys(input, allowed...); err != nil {
		return nil, err
	}
	return b.execute(ctx, target, repoinput.Action(method), options, scope)
}

func hookMutationValues(raw any, fields []string, target *collection.Collection, update bool) (object, error) {
	values, ok := raw.(object)
	if !ok {
		return nil, fmt.Errorf("hook values must be an object")
	}
	for name, value := range values {
		field, known := target.Fields[name]
		if !known || !slices.Contains(fields, name) || field.Managed || update && slices.Contains(target.PrimaryKey, name) {
			return nil, fmt.Errorf("the hook cannot write the selected field")
		}
		if expressions, ok := value.(object); ok && update {
			if expressions["multiply"] != nil || expressions["divide"] != nil {
				return nil, fmt.Errorf("unsupported hook arithmetic operation")
			}
		}
	}
	return values, nil
}

func (b *repositoryHookBridge) write(ctx context.Context, target *collection.Collection, method string, input object) (any, error) {
	operation := map[string]string{"createOne": "create", "updateMany": "update", "deleteMany": "delete", "upsertOne": "update"}[method]
	policy, fields, err := b.authorized(ctx, target, operation)
	if err != nil {
		return nil, err
	}
	scope, err := hookScope(target, policy)
	if err != nil {
		return nil, err
	}
	if method == "createOne" {
		if err := allowKeys(input, "values"); err != nil {
			return nil, err
		}
		values, err := hookMutationValues(input["values"], fields, target, false)
		if err != nil {
			return nil, err
		}
		record, err := b.execute(ctx, target, repoinput.CreateOne, object{"values": values}, scope)
		return object{"record": hookRecord(record, fields)}, err
	}
	filter, err := scalarHookFilter(input["filter"], fields)
	if err != nil {
		return nil, err
	}
	if filter == nil {
		return nil, hookDataError(method + " requires a filter.")
	}
	selection := slices.Clone(target.PrimaryKey)
	if len(selection) == 0 {
		return nil, fmt.Errorf("a mutating hook needs a primary key")
	}
	if target.OptimisticLock != "" {
		selection = append(selection, target.OptimisticLock)
	}
	options := object{"filter": filter, "select": hookSelect(selection, target.Name), "limit": int64(maxHookRows + 1)}
	rows, err := b.execute(ctx, target, repoinput.FindMany, options, scope)
	if err != nil {
		return nil, err
	}
	matches, ok := rows.([]repoinput.Object)
	if !ok {
		return nil, fmt.Errorf("approval repository returned an unexpected row list")
	}
	if len(matches) > maxHookRows {
		return nil, hookDataError("The write matches more than 200 rows.")
	}
	if method == "upsertOne" {
		if err := allowKeys(input, "filter", "create", "update"); err != nil {
			return nil, err
		}
		unique := func(names []string) bool {
			if len(names) != len(filter) {
				return false
			}
			for _, name := range names {
				if filter[name] == nil {
					return false
				}
			}
			return true
		}
		if !unique(target.PrimaryKey) && !slices.ContainsFunc(target.Unique, unique) {
			return nil, fmt.Errorf("upsertOne requires an exact unique identity")
		}
		if len(matches) == 0 {
			createScope, createFields, err := b.authorized(ctx, target, "create")
			if err != nil {
				return nil, err
			}
			predicate, err := hookScope(target, createScope)
			if err != nil {
				return nil, err
			}
			values, err := hookMutationValues(input["create"], createFields, target, false)
			if err != nil {
				return nil, err
			}
			values = maps.Clone(values)
			for field, key := range filter {
				if supplied, ok := values[field]; ok && jsonText(supplied) != jsonText(key) {
					return nil, fmt.Errorf("the create key does not match the upsert filter")
				}
				values[field] = key
			}
			values, err = hookMutationValues(values, createFields, target, false)
			if err != nil {
				return nil, err
			}
			record, err := b.execute(ctx, target, repoinput.CreateOne, object{"values": values}, predicate)
			return object{"record": hookRecord(record, createFields)}, err
		}
		if len(matches) != 1 {
			return nil, fmt.Errorf("the upsert identity is not unique")
		}
		values, err := hookMutationValues(input["update"], fields, target, true)
		if err != nil {
			return nil, err
		}
		record, err := b.mutateRow(ctx, target, repoinput.UpdateOne, filter, matches[0], values, scope)
		return object{"record": hookRecord(record, fields)}, err
	}
	if method == "deleteMany" {
		if err := allowKeys(input, "filter"); err != nil {
			return nil, err
		}
		for _, row := range matches {
			if _, err := b.mutateRow(ctx, target, repoinput.DeleteOne, filter, row, nil, scope); err != nil {
				return nil, err
			}
		}
		return object{"deletedCount": len(matches)}, nil
	}
	if err := allowKeys(input, "filter", "values"); err != nil {
		return nil, err
	}
	values, err := hookMutationValues(input["values"], fields, target, true)
	if err != nil {
		return nil, err
	}
	for _, row := range matches {
		if _, err := b.mutateRow(ctx, target, repoinput.UpdateOne, filter, row, values, scope); err != nil {
			return nil, err
		}
	}
	return object{"updatedCount": len(matches)}, nil
}

func hookRecord(row any, fields []string) object {
	result := object{}
	for field, value := range asObject(row) {
		if slices.Contains(fields, field) {
			result[field] = value
		}
	}
	return result
}
func (b *repositoryHookBridge) mutateRow(ctx context.Context, target *collection.Collection, action repoinput.Action, filter, row, values object, scope object) (any, error) {
	identity := maps.Clone(filter)
	for _, primary := range target.PrimaryKey {
		identity[primary] = row[primary]
	}
	options := object{"filter": identity}
	if values != nil {
		options["values"] = values
	}
	if target.OptimisticLock != "" {
		options["ifVersion"] = row[target.OptimisticLock]
	}
	return b.execute(ctx, target, action, options, scope)
}
