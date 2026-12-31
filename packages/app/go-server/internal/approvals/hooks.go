package approvals

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"github.com/evanw/esbuild/pkg/api"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/migration"
)

const hookLibrary = "@nocobase/app-plugin-approvals/hooks"

// Hook modules run without network, filesystem, application credentials or
// ambient database authority. Explicit host effects need a dedicated bridge.
const hookWrapper = `
import declaration from '#hook';
export async function invoke(input, host) {
  if (!declaration || declaration.__approvalEvent !== true || typeof declaration.run !== 'function')
    throw new Error('Expected one hook declaration for this event.');
  if ((declaration.when?.action && !declaration.when.action.includes(input.action)) ||
      (declaration.when?.outcome && !declaration.when.outcome.includes(input.outcome))) return {};
  const { before, messages, ...data } = input;
  let rejection, refChanged = false, reference, document = data.document;
  const updateReference = value => {
    reference = value; refChanged = true;
    document = { ...document, refKey: value };
  };
  const reads = ['findOne', 'findMany', 'count', 'exists'];
  const writes = ['createOne', 'updateMany', 'upsertOne', 'deleteMany'];
  const idempotencyKey = JSON.stringify([data.idempotencyKey, declaration.id]);
  const methods = (names, call) => Object.freeze(Object.fromEntries(names.map(name => [name, async options => call(name, options ?? {})])));
  const repository = name => methods(before ? reads : [...reads, ...writes], (method, options) => host('repository', name, method, options));
  const connection = name => Object.freeze({
    repository: collection => methods(reads, (method, options) => host('external', name, collection, {method, options, idempotencyKey})),
    ...(!before ? {outbox: collection => methods(writes, (method, options) => host('outbox', name, collection, {method, options, idempotencyKey}))} : {}),
  });
  const log = Object.freeze(Object.fromEntries(['info', 'warn', 'error'].map(level => [level, (message, details) => host('log', level, message, {details})])));
  const t = (key, vars) => String(Object.hasOwn(messages, key) ? messages[key] : key)
    .replace(/{{\s*([^}]+?)\s*}}/g, (_, name) => Object.hasOwn(vars ?? {}, name) ? String(vars[name]) : '');
  const context = Object.freeze({
    ...data, t, get document() { return document; },
    idempotencyKey,
    db: Object.freeze({repository, connection}), log,
    fn: async (name, args) => {
      const result = await host('function', name, '', {args, idempotencyKey});
      if (result.refChanged && !before) updateReference(result.reference);
      return result.value;
    },
    ...(before ? {reject: (items) => { rejection = Array.isArray(items) ? items : [items]; return rejection; }} : {
      enqueue: async (name, args, options = {}) => host('enqueue', name, '', {args, options, idempotencyKey}),
      writeBack: async (value, options) => {
        if (value == null) return [];
        const field = value === data.values ? '' : Object.keys(data.values).find(name => typeof value === 'object' && data.values[name] === value);
        if (field === undefined) throw new Error('Pass ctx.values or one of its top-level objects or arrays to writeBack.');
        return host('writeBack', field, '', options);
      },
      setRefKey: async (value) => {
        await host('setRefKey', '', '', {value});
        updateReference(value);
      },
    }),
  });
  const result = await declaration.run(context);
  if (rejection) {
    if (!rejection.length || rejection.length > 50 || rejection.some(issue => !issue ||
        typeof issue.message !== 'string' || !issue.message.length || issue.message.length > 2000 ||
        (issue.field !== undefined && (typeof issue.field !== 'string' || issue.field.length > 512)) ||
        (issue.row !== undefined && (!Number.isSafeInteger(issue.row) || issue.row < 0)))) throw new Error('Invalid hook rejection.');
    return {rejection};
  }
  if (!before) return refChanged ? {refChanged, reference} : {};
  if (result == null) return {};
  if (typeof result !== 'object' || Array.isArray(result) || Object.keys(result).some(key => key !== 'set') ||
      (result.set !== undefined && (result.set === null || typeof result.set !== 'object' || Array.isArray(result.set))))
    throw new Error('Invalid interceptor result.');
  return result;
}`

//go:embed hook-library.ts
var hookLibrarySource string

type hookProgram struct {
	module *moejs.Module
	entry  moejs.Hook
}

type hookInput struct {
	event, column, action, outcome string
	actor                          viewer
	run                            run
	previous                       object
	before, system                 bool
	nodeRun                        int64
	task                           task
	comment, target, auto          string
}

type hookResult struct {
	Set        object  `json:"set"`
	RefChanged bool    `json:"refChanged"`
	Reference  *string `json:"reference"`
	Rejection  []struct {
		Field, Message string
		Row            *int
	} `json:"rejection"`
}

func (result hookResult) violations() []apierror.FieldViolation {
	violations := make([]apierror.FieldViolation, 0, len(result.Rejection))
	for _, issue := range result.Rejection {
		field := "values"
		if issue.Field != "" {
			name := issue.Field
			if issue.Row != nil {
				name = strings.Replace(name, ".", "["+strconv.Itoa(*issue.Row)+"].", 1)
			}
			field += "." + name
		}
		violations = append(violations, apierror.FieldViolation{Field: field, Description: issue.Message, Row: issue.Row})
	}
	return violations
}

func fieldChanges(previous, edited, values object) object {
	changes := object{}
	for name, value := range values {
		old, exists := previous[name]
		if exists && reflect.DeepEqual(old, value) {
			continue
		}
		change := object{"from": old, "to": value}
		if before, ok := edited[name]; !ok || !reflect.DeepEqual(before, value) {
			change["computed"] = true
		}
		changes[name] = change
	}
	return changes
}

func hookFailure(event, kind string) error {
	return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Reason: "HOOK_FAILED", Domain: "approvalFlows", Message: "The approval hook failed.", Metadata: object{"event": event, "kind": kind}})
}

func compileHook(files map[string]string, file string) (hookProgram, error) {
	bundle := api.Build(api.BuildOptions{
		EntryPoints: []string{"#entry"}, Bundle: true, Write: false, Format: api.FormatESModule, Platform: api.PlatformNeutral,
		Target: api.ES2022, LogLevel: api.LogLevelSilent,
		Plugins: []api.Plugin{{Name: "approval-hook-sources", Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				load := func(file string) api.OnResolveResult {
					return api.OnResolveResult{Namespace: "approval-hook", Path: file}
				}
				if args.Path == "#entry" && args.Kind == api.ResolveEntryPoint {
					return load("#entry"), nil
				}
				if args.Importer == "#entry" && args.Path == "#hook" {
					return load(file), nil
				}
				if args.Path == hookLibrary {
					return load(hookLibrary), nil
				}
				if strings.HasPrefix(args.Path, "./") || strings.HasPrefix(args.Path, "../") {
					resolved := path.Clean(path.Join(path.Dir(args.Importer), args.Path))
					if strings.HasPrefix(resolved, "lib/") && path.Dir(resolved) == "lib" {
						if path.Ext(resolved) == "" {
							resolved += ".ts"
						}
						if path.Ext(resolved) == ".ts" && files[resolved] != "" {
							return load(resolved), nil
						}
					}
				}
				return api.OnResolveResult{}, fmt.Errorf("approval hook import %q is not allowed", args.Path)
			})
			build.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: "approval-hook"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				source := files[args.Path]
				if args.Path == "#entry" {
					source = hookWrapper
				} else if args.Path == hookLibrary {
					source = hookLibrarySource
				}
				return api.OnLoadResult{Contents: &source, Loader: api.LoaderTS}, nil
			})
		}}},
	})
	if len(bundle.Errors) > 0 {
		return hookProgram{}, fmt.Errorf("%s", bundle.Errors[0].Text)
	}
	if len(bundle.OutputFiles) != 1 {
		return hookProgram{}, fmt.Errorf("approval hook output was not generated")
	}
	module, err := moejs.CompileTS(file, string(bundle.OutputFiles[0].Contents))
	if err != nil {
		return hookProgram{}, err
	}
	entry, err := module.Hook("invoke")
	return hookProgram{module, entry}, err
}

type hookBudget struct {
	calls int
	spent time.Duration
}

func (program hookProgram) call(ctx context.Context, data object, budget *hookBudget, invoke func(context.Context, string, string, string, object) (any, error)) (hookResult, error) {
	start := time.Now()
	defer func() { budget.spent += time.Since(start) }()
	ctx, cancel := context.WithTimeout(ctx, min(time.Second, 3*time.Second-budget.spent))
	defer cancel()
	at := now()
	runtime := moejs.NewRuntime(moejs.Options{DisableDynamicCode: true, MemoryLimit: 16 << 20, Clock: func() time.Time { return at }})
	var result hookResult
	err := runtime.RunContext(ctx, func(rt *moejs.Runtime) error {
		if err := rt.Load(program.module); err != nil {
			return err
		}
		input, err := rt.ParseJSONString(jsonText(data))
		if err != nil {
			return err
		}
		var failure error
		host := rt.Function("approvalHost", 4, func(_ *engine.Realm, _ moejs.Value, arguments []moejs.Value) (out moejs.Value, err error) {
			if failure != nil {
				return engine.Undefined(), failure
			}
			// Capability errors abort the whole operation even if the hook catches the rejection.
			defer func() { failure = err }()
			budget.calls++
			if budget.calls > 50 {
				return engine.Undefined(), errors.New("the hook exceeded 50 capability calls")
			}
			if len(arguments) != 4 || !arguments[0].IsString() || !arguments[1].IsString() || !arguments[2].IsString() {
				return engine.Undefined(), fmt.Errorf("the approval hook arguments are invalid")
			}
			raw, err := rt.AppendJSON(nil, arguments[3])
			if err != nil || len(raw) > 256<<10 {
				return engine.Undefined(), fmt.Errorf("the approval hook arguments exceed the allowed size")
			}
			var options object
			decoder := json.NewDecoder(strings.NewReader(string(raw)))
			decoder.UseNumber()
			if err := decoder.Decode(&options); err != nil || options == nil {
				return engine.Undefined(), fmt.Errorf("the approval hook options must be an object")
			}
			value, err := invoke(ctx, arguments[0].String(), arguments[1].String(), arguments[2].String(), options)
			if err != nil {
				return engine.Undefined(), err
			}
			response := jsonText(value)
			if len(response) > 2<<20 {
				return engine.Undefined(), fmt.Errorf("the approval hook result exceeds the allowed size")
			}
			return rt.ParseJSONString(response)
		})
		value, err := rt.Call(program.entry, input, host)
		if failure != nil {
			return failure
		}
		if err != nil {
			return err
		}
		if value.IsObject() {
			if state, out, ok := value.AsObject().PromiseResult(); ok {
				if state == engine.PromiseRejected {
					return fmt.Errorf("%s", out.String())
				}
				if state != engine.PromiseFulfilled {
					return fmt.Errorf("approval hook did not resolve in the transaction")
				}
				value = out
			}
		}
		return rt.Unmarshal(value, &result)
	})
	return result, err
}

func (s *service) hookFor(def version, file string) (hookProgram, error) {
	key := sha(def.Hash + "\x00" + file)
	if cached, found := s.hooks.Load(key); found {
		return cached.(hookProgram), nil
	}
	program, err := compileHook(def.Files, file)
	if err == nil {
		s.hooks.Store(key, program)
	}
	return program, err
}

func openTask(status string) bool {
	return status == "pending" || status == "waiting" || status == "unassigned"
}

func nodePolicy(step *node) object {
	mode, order := step.Mode, "parallel"
	if sequential(step) {
		mode, order = "all", "sequential"
	}
	if mode == "" {
		mode = "any"
	}
	return object{"name": mode, "settings": object{"order": order}}
}

func nodeVerdict(step *node, seats []task, acting int64, action string) object {
	var projected string
	switch action {
	case "approve", "autoApprove":
		projected = "approved"
	case "done":
		projected = "done"
	case "reject":
		projected = "rejected"
	}
	statusOf := func(seat task) string {
		if seat.ID == acting && projected != "" {
			return projected
		}
		return seat.Status
	}
	policy := nodePolicy(step)
	blocked := make(map[int64]bool)
	for _, seat := range seats {
		if seat.Parent.Valid && openTask(statusOf(seat)) {
			blocked[seat.Parent.Int64] = true
		}
	}
	var positive, busy, open bool
	activate := []string{}
	for _, seat := range seats {
		status := statusOf(seat)
		if seat.Kind == "cc" || seat.CompletionMode.String == "opinion" || status == "cancelled" || status == "transferred" {
			continue
		}
		switch {
		case blocked[seat.ID]:
			busy = true
		case status == "rejected":
			return object{"kind": "fail"}
		case status == "approved" || status == "done":
			positive = true
		case status == "waiting":
			activate = append(activate, id(seat.ID))
		case openTask(status):
			open = true
		}
	}
	if !busy && positive && (policy["name"] == "any" || !open && len(activate) == 0) {
		return object{"kind": "pass"}
	}
	if sequential(step) {
		if busy || open {
			activate = activate[:0]
		} else if len(activate) > 1 {
			activate = activate[:1]
		}
	}
	return object{"kind": "continue", "activate": activate}
}

func hookPerson(ctx context.Context, db migration.Conn, key string) (object, error) {
	if key == "" {
		return nil, nil
	}
	who, err := person(ctx, db, key)
	if err == nil && who == nil {
		who = object{"id": key, "nickname": key}
	}
	return who, err
}

func nodeHookContext(ctx context.Context, db migration.Conn, model workflow, input hookInput, stepKey, moment string, args object) ([]any, error) {
	var round int
	if err := db.QueryRowContext(ctx, `SELECT attempt FROM approval_flow_node_runs WHERE id=?`, input.nodeRun).Scan(&round); err != nil {
		return nil, err
	}
	seats, err := tasks(ctx, db, `WHERE node_run_id=? ORDER BY id`, input.nodeRun)
	if err != nil {
		return nil, err
	}
	step := model.Places[stepKey]
	refs := make(map[string]object)
	replaced := make(map[int64]bool)
	for _, seat := range seats {
		if seat.From.Valid {
			replaced[seat.From.Int64] = true
		}
		key := seat.Assignee.String
		if _, exists := refs[key]; !exists {
			who, err := hookPerson(ctx, db, key)
			if err != nil {
				return nil, err
			}
			refs[key] = who
		}
	}
	nodeContext := object{"key": stepKey, "name": nodeName(model, stepKey, input.actor.locale), "type": step.Type}
	args["node"], args["round"] = nodeContext, round
	assignees := []object{}
	active := make([]task, 0, len(seats))
	for _, seat := range seats {
		if replaced[seat.ID] {
			continue
		}
		active = append(active, seat)
		if who := refs[seat.Assignee.String]; who != nil {
			assignees = append(assignees, object{"id": who["id"], "nickname": who["nickname"], "vacant": false})
		}
	}
	args["assignees"] = assignees
	if input.target != "" {
		args["target"] = object{"node": input.target}
	}
	if step.Type == "approve" || step.Type == "handle" {
		nodeContext["policy"] = nodePolicy(step)
		nodeContext["verdict"] = nodeVerdict(step, seats, 0, "")
	}
	identity := []any{round}
	switch moment {
	case "beforeAct", "afterAct":
		current := input.task
		taskRef := object{"id": id(current.ID), "user": refs[current.Assignee.String], "kind": current.Kind}
		if current.Seq.Valid {
			taskRef["order"] = current.Seq.Int64
		}
		var approved, pending int
		var auto any = false
		if input.auto != "" {
			auto = input.auto
		}
		for _, seat := range active {
			if seat.Status == "approved" || seat.Status == "done" {
				approved++
			}
			if openTask(seat.Status) {
				pending++
			}
			if seat.ID == current.ID && seat.Auto.Valid {
				auto = seat.Auto.String
			}
		}
		for _, seat := range seats {
			if current.Parent.Valid && seat.ID == current.Parent.Int64 && seat.Assignee.Valid {
				taskRef["addedBy"] = refs[seat.Assignee.String]
				break
			}
		}
		verdict := nodeVerdict(step, active, current.ID, input.action)
		nodeContext["verdict"] = verdict
		args["task"], args["auto"], args["comment"] = taskRef, auto, nullable(input.comment)
		args["progress"] = object{"total": len(active), "approved": approved, "pending": pending}
		args["completes"] = input.action == "return" || verdict["kind"] != "continue"
		identity = append(identity, id(current.ID), input.action, input.run.Revision)
		if input.before {
			identity = append([]any{stepKey}, identity...)
		}
	case "afterLeave":
		actions := []object{}
		for _, seat := range seats {
			if seat.Kind == "cc" {
				continue
			}
			action, status := seat.Status, "done"
			var auto any = false
			if seat.Auto.Valid {
				auto, action = seat.Auto.String, "autoApprove"
			} else {
				switch action {
				case "approved":
					action = "approve"
				case "rejected":
					action = "reject"
				case "returned":
					action = "return"
				case "transferred":
					action = "transfer"
				}
			}
			if seat.Status == "cancelled" {
				status = "cancelled"
			}
			actions = append(actions, object{"user": refs[seat.Assignee.String], "action": action, "comment": nullString(seat.Comment), "at": timestamp(seat.Acted), "auto": auto, "status": status})
		}
		args["actions"] = actions
	}
	return identity, nil
}

func (s *service) runHook(ctx context.Context, db migration.Conn, doc *document, def version, model workflow, input hookInput) (hookResult, error) {
	file := "hooks/" + input.event + ".ts"
	if def.Files[file] == "" {
		return hookResult{}, nil
	}
	program, err := s.hookFor(def, file)
	if err != nil {
		return hookResult{}, hookFailure(input.event, "compile")
	}
	applicant, err := hookPerson(ctx, db, doc.Applicant)
	if err != nil {
		return hookResult{}, err
	}
	actor := object{"system": true}
	if input.actor.id != "" && !input.system {
		actor, err = hookPerson(ctx, db, input.actor.id)
		if err != nil {
			return hookResult{}, err
		}
	}
	initial := input.run.Initial
	if initial == nil {
		initial = object{}
	}
	changes := doc.Changes
	if input.before {
		changes = fieldChanges(input.previous, doc.Values, doc.Values)
	} else if changes == nil {
		changes = object{}
	}
	at := input.run.OperationAt
	if at.IsZero() {
		at = now()
	}
	arguments := object{"before": input.before, "event": input.event, "values": doc.Values, "initialValues": initial, "changes": changes, "messages": model.texts(input.actor.locale), "now": timestamp(at), "locale": input.actor.locale, "actor": actor, "document": object{"id": id(doc.ID), "title": doc.Title, "refKey": nullString(doc.Ref), "applicant": applicant, "status": doc.Status, "version": def.No, "run": input.run.Seq}}
	if input.before {
		arguments["previous"] = input.previous
	}
	if input.action != "" {
		arguments["action"] = input.action
	}
	if input.outcome != "" {
		arguments["outcome"] = input.outcome
	}
	if input.event == "beforeStart" || input.event == "afterStart" {
		arguments["resubmit"] = input.action == "resubmit"
	}
	if input.event == "afterEnd" {
		arguments["comment"] = nullable(input.comment)
	}
	identity := []any{id(doc.ID), input.run.Seq, input.event, nil}
	parts := strings.Split(input.event, ".")
	if len(parts) == 3 && parts[0] == "node" {
		suffix, err := nodeHookContext(ctx, db, model, input, parts[1], parts[2], arguments)
		if err != nil {
			return hookResult{}, err
		}
		identity[3] = parts[1]
		identity = append(identity, suffix...)
	}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return hookResult{}, err
	}
	arguments["idempotencyKey"] = string(encoded)
	bridge := newRepositoryHookBridge(s, db, input, doc, model)
	bridge.person = actor
	var budget *hookBudget
	if pending, ok := unwrapApprovalConn(db).(*functionTransaction); ok {
		budget = &pending.budget
	} else {
		budget = &hookBudget{}
	}
	answer, err := program.call(ctx, arguments, budget, bridge.invoke)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return hookResult{}, hookFailure(input.event, "timeout")
		}
		if errors.Is(err, moejs.ErrMemoryLimit) {
			return hookResult{}, hookFailure(input.event, "memory")
		}
		var public *apierror.Error
		if errors.As(err, &public) {
			return hookResult{}, public
		}
		return hookResult{}, hookFailure(input.event, "error")
	}
	if len(answer.Rejection) > 0 {
		return answer, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "HOOK_REJECTED", Domain: "approvalFlows", Message: "The approval hook rejected this operation.", FieldViolations: answer.violations(), Metadata: object{"event": input.event}})
	}
	if input.before && len(answer.Set) > 0 {
		permissions := model.access(nil, input.column)
		for key, value := range answer.Set {
			field := model.field(key)
			access := permissions[key]
			source := relationSource(field)
			if field == nil || asString(source["target"]) != "" || len(asList(source["fields"])) != 0 || access == "edit" || access == "req" {
				return answer, hookFailure(input.event, "set")
			}
			if err := checkField(field, key, value); err != nil {
				return answer, hookFailure(input.event, "set")
			}
		}
	}
	if answer.RefChanged && !input.before {
		if answer.Reference == nil {
			doc.Ref.Valid = false
		} else {
			doc.Ref.String, doc.Ref.Valid = *answer.Reference, true
		}
		if _, err := db.ExecContext(ctx, `UPDATE approval_flow_documents SET ref_key=?,updated_at=? WHERE id=?`, doc.Ref, now(), doc.ID); err != nil {
			return answer, err
		}
	}
	return answer, nil
}
