package tsroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"nocobase.local/server/internal/audit"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/scheduler"
	"nocobase.local/server/internal/script"
)

const SchedulerPlugin = "@nocobase/app-plugin-scheduler"
const schedulerResource = "scheduler.schedules"

type schedulerAudit struct {
	Resource, Collection, Key string
	OperationName             struct{ NS, Key, DefaultValue string }
}

func validateSchedulerRoutes(spec manifest, options Options) error {
	if !options.InspectSubscriptions && (options.Scheduler == nil || options.Query == nil || options.Authorization == nil || options.Authorization.Permissions == nil || !options.Authorization.Scheduler) {
		return errors.New("scheduler requires a trusted job backend")
	}
	const schedule = "/scheduler/schedules/:scheduleId"
	const occurrence = "/scheduler/occurrences"
	expected := map[string]string{
		"GET /scheduler/schedules": "", "GET " + schedule: "", "GET " + schedule + "/occurrences": "", "GET " + occurrence: "",
		"POST " + schedule + "/enable": ":scheduleId", "POST " + schedule + "/disable": ":scheduleId", "POST " + schedule + "/run": ":scheduleId", "POST " + occurrence + "/:occurrenceId/retry": ":occurrenceId", "PATCH /scheduler/config": "scheduler",
	}
	for _, d := range spec.Routes {
		key := d.Method + " " + d.Path
		target, ok := expected[key]
		if !ok || d.Scope != "api" || !d.Auth || !d.Authz || d.StandaloneAuth || (d.SchedulerAudit != nil) != (target != "") {
			return errors.New("invalid scheduler route: " + key)
		}
		if a := d.SchedulerAudit; a != nil && (a.Key != target || a.Resource == "" || a.Collection == "" || a.OperationName.NS != SchedulerPlugin || !strings.HasPrefix(a.OperationName.Key, "audit.operations.")) {
			return errors.New("invalid scheduler audit declaration: " + key)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		return errors.New("missing scheduler route")
	}
	return nil
}

func (a *schedulerAudit) wrap(operation json.RawMessage, next http.Handler) (http.Handler, error) {
	var spec struct {
		OperationID string `json:"operationId"`
	}
	if json.Unmarshal(operation, &spec) != nil || spec.OperationID == "" {
		return nil, errors.New("missing scheduler operation ID")
	}
	return audit.DescribeAudit(audit.RouteOptions{Action: spec.OperationID, Resource: a.Resource, OperationName: a.OperationName.DefaultValue, OperationNameI18n: &audit.Translation{Namespace: a.OperationName.NS, Key: a.OperationName.Key}, Target: func(r *http.Request) audit.Targets {
		key := a.Key
		if strings.HasPrefix(key, ":") {
			key = r.PathValue(key[1:])
		}
		return audit.Targets{Targets: []audit.Target{{Collection: a.Collection, Key: key}}}
	}}, next.ServeHTTP), nil
}

type schedulerKey struct{}
type schedulerInvocation struct {
	method     string
	actor      string
	authorized bool
}

func (s *serviceRuntime) runPrune(ctx context.Context, _ scheduler.Run) (map[string]any, error) {
	var summary map[string]any
	ctx = context.WithValue(script.Maintenance(ctx), schedulerKey{}, &schedulerInvocation{method: "prune", authorized: true})
	err := s.invokeJSON(ctx, map[string]bool{"pruneSchedules": true}, &summary)
	return summary, err
}

func (g *providerGeneration) readSchedules(ctx context.Context, id string, list bool, payload json.RawMessage) (out json.RawMessage, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	defer func() {
		if err != nil && !errors.Is(err, script.ErrClosed) && !errors.Is(err, script.ErrPoisoned) {
			discard, _ := json.Marshal(map[string]any{"schedulerResume": map[string]any{"id": id, "cancel": true}})
			_, cleanup := g.Invoke(context.WithoutCancel(ctx), discard)
			err = errors.Join(err, cleanup)
		}
	}()
	remaining := 32
	for round := 0; ; round++ {
		out, err = g.Invoke(ctx, payload)
		if err != nil {
			return nil, err
		}
		var reply struct {
			SchedulerRead *struct {
				ID      string
				List    bool
				Queries []json.RawMessage
			}
		}
		if err = json.Unmarshal(out, &reply); err != nil || reply.SchedulerRead == nil {
			return out, err
		}
		read := reply.SchedulerRead
		if read.ID != id || read.List != (list && round == 0) || len(read.Queries) > remaining || read.List != (len(read.Queries) == 0) || round >= 12 {
			return nil, errors.New("invalid scheduler read continuation")
		}
		resume := map[string]any{"id": id}
		if read.List {
			snapshot, e := g.call(ctx, "scheduler.settings.read", json.RawMessage("{}"))
			if e != nil {
				return nil, e
			}
			resume["settings"] = snapshot
			probe, stop := context.WithTimeout(ctx, 3*time.Second)
			if count, e := g.call(probe, "scheduler.count", json.RawMessage(`{"scope":"`+SchedulerPlugin+`"}`)); e == nil {
				resume["count"] = count
			}
			stop()
			if queues, e := g.call(ctx, "scheduler.queues", json.RawMessage("{}")); e == nil {
				resume["queues"] = queues
			}
		} else {
			remaining -= len(read.Queries)
			values := make([]json.RawMessage, len(read.Queries))
			for i, query := range read.Queries {
				var spec struct{ Operation string }
				if len(query) > 256<<10 || json.Unmarshal(query, &spec) != nil || spec.Operation != "select" {
					return nil, errors.New("invalid scheduler select")
				}
				values[i], err = g.call(ctx, "tsquery.execute", query)
				if err != nil {
					return nil, err
				}
			}
			resume["values"] = values
		}
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		payload, err = json.Marshal(map[string]any{"schedulerResume": resume})
		if err != nil {
			return nil, err
		}
	}
}

func (s *serviceRuntime) schedulerCall(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, error) {
	backend := s.options.Scheduler
	if backend == nil {
		return nil, errors.New("scheduler unavailable")
	}
	call, _ := ctx.Value(schedulerKey{}).(*schedulerInvocation)
	phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase)
	if phase != nil {
		switch phase.command {
		case "start":
			if method == "scheduler.register" {
				return json.RawMessage("null"), backend.RegisterPrune(ctx, payload, s.runPrune)
			}
		case "ready":
			if method == "scheduler.registered" || method == "scheduler.disable" {
				return backend.ExecutorCall(ctx, method, payload)
			}
		}
		if method == "scheduler.settings.read" && (phase.command == "start" || phase.command == "ready") {
			return backend.ConfigCall(ctx, method, "", payload)
		}
	}
	if call != nil && call.authorized {
		switch method {
		case "scheduler.settings.read":
			return backend.ConfigCall(ctx, method, "", payload)
		case "scheduler.settings.update":
			if call.method == http.MethodPatch {
				return backend.ConfigCall(ctx, method, call.actor, payload)
			}
		case "scheduler.count", "scheduler.registered", "scheduler.queues", "scheduler.cron":
			return backend.ExecutorCall(ctx, method, payload)
		case "scheduler.enable", "scheduler.disable", "scheduler.trigger", "scheduler.exists":
			if call.method == http.MethodPost {
				return backend.ExecutorCall(ctx, method, payload)
			}
		}
	}
	return nil, errors.New("invalid scheduler invocation")
}

func schedulerDatabaseAllowed(ctx context.Context, method string, payload json.RawMessage) bool {
	if phase, _ := ctx.Value(startupPhaseKey{}).(*startupPhase); phase != nil {
		return phase.command == "ready"
	}
	call, _ := ctx.Value(schedulerKey{}).(*schedulerInvocation)
	return call != nil && call.authorized && (call.method == "prune" || call.method == http.MethodPost || call.method == http.MethodGet && !startupHasEffects(method, payload))
}

func (c *schedulerInvocation) record(check authorization.Check, allowed bool) {
	action := "manage"
	if c.method == http.MethodGet {
		action = "read"
	}
	if check == authorization.ActionAccess(schedulerResource, action) {
		c.authorized = allowed
	}
}
