package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/runners"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type endpoint func(*http.Request) (any, object, error)

func serve(mux *http.ServeMux, pattern string, handler endpoint) {
	mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		result, meta, err := handler(r)
		if err != nil {
			return err
		}
		body := object{"data": result}
		if meta != nil {
			body["meta"] = meta
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(body)
	}))
}
func result(value any, err error) (any, object, error) { return value, nil, err }
func readBody(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, 16<<20))
	err := decoder.Decode(out)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil || decoder.Decode(new(any)) != io.EOF {
		return invalid("Invalid JSON request.")
	}
	return nil
}
func denied() error {
	return failure(apierror.PermissionDenied, "FORBIDDEN", "This action is forbidden.")
}
func fields(row object, names string) object { return project(row, names) }
func subjectRef(row object) object {
	return object{"kind": row["subject_kind"], "id": row["subject_id"]}
}
func filters(where string, args []any, q url.Values, prefix string, keys ...string) (string, []any) {
	cols := map[string]string{"status": `"status"`, "subjectKind": `"subject_kind"`, "subjectId": `"subject_id"`, "agentId": `"agent_id"`}
	for _, key := range keys {
		if value := q.Get(key); value != "" {
			where += " AND " + prefix + cols[key] + "=?"
			args = append(args, value)
		}
	}
	return where, args
}

type page struct {
	size     int
	position object
}

func pagination(r *http.Request, key string, fallback, maximum int) (page, error) {
	size, err := pageSize(r, "pageSize", fallback, maximum)
	if err != nil {
		return page{}, err
	}
	p := page{size: size}
	if token := r.URL.Query().Get(key); token != "" {
		p.position, err = parseCursor(token)
		if err != nil || text(p.position["createdAt"]) == "" {
			return page{}, invalid("Invalid page token.")
		}
	}
	return p, nil
}
func (p page) before(date, id, where string, args []any) (string, []any) {
	if p.position == nil {
		return where, args
	}
	at := database.UTCDateTime(text(p.position["createdAt"]))
	return where + " AND (" + date + "<? OR (" + date + "=? AND " + id + "<?))", append(args, at, at, p.position["id"])
}
func (p page) finish(rows []object, _ string, _ string) ([]object, object) {
	return paged(rows, p.size)
}

func Register(mux *http.ServeMux, h *host.Host) error {
	run := runWork
	ms, err := runSetting(h, "retryBaseDelayMs", int(run.retryBase.Milliseconds()))
	if err != nil {
		return err
	}
	run.retryBase = time.Duration(min(ms, 600000)) * time.Millisecond
	redactions := &reportRedactions{}
	run.redactions = redactions
	serve(mux, "POST /api/agents/runners/claim", claimRoute(h, redactions))
	for _, kind := range []workKind{run, jobWork} {
		plural, param := "jobs", "jobId"
		if kind.run {
			plural, param = "runs", "runId"
		}
		path := "/api/agents/runners/" + plural + "/{" + param + "}/"
		serve(mux, "GET "+path+"status", workRoute(h, kind, param, "status", redactions))
		for _, action := range []string{"start", "lease", "events", "complete", "fail", "cancelAck"} {
			serve(mux, "POST "+path+action, workRoute(h, kind, param, action, redactions))
		}
	}
	for _, prefix := range []string{"/api/me/agents", "/api/settings/agents"} {
		personal := strings.Contains(prefix, "/me/")
		path := prefix + "/runs"
		serve(mux, "GET "+path, runRoute(h, personal, "list"))
		path += "/{runId}"
		serve(mux, "GET "+path, runRoute(h, personal, "detail"))
		for _, action := range []string{"brief", "events", "cancel", "retry"} {
			method := "GET "
			if action == "cancel" || action == "retry" {
				method = "POST "
			}
			serve(mux, method+path+"/"+action, runRoute(h, personal, action))
		}
		serve(mux, "GET "+prefix+"/runners/{runnerId}/runs", runnerHistory(h, personal))
	}
	const requests = "/api/agents/runRequests"
	serve(mux, "GET "+requests, requestRoute(h, ""))
	serve(mux, "GET "+requests+"/{requestId}", requestRoute(h, ""))
	for _, action := range []string{"confirm", "reject", "withdraw", "runAsMe"} {
		serve(mux, "POST "+requests+"/{requestId}/"+action, requestRoute(h, action))
	}
	registerCredentials(mux, h, redactions)
	return registerMaintenance(h)
}

func claimRoute(h *host.Host, redactions *reportRedactions) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		start := time.Now()
		deadline := start.Add(pollTimeout)
		ctx, cancel := context.WithDeadline(ctx, deadline.Add(5*time.Second))
		defer cancel()
		id, served, err := runners.AuthenticateClaim(ctx, h, r, true)
		if err != nil {
			return nil, nil, err
		}
		wait := r.URL.Query().Get("wait")
		if wait != "" && wait != "1" && wait != "0" && wait != "true" && wait != "false" {
			return nil, nil, invalid("Invalid wait value.")
		}
		hold := wait == "true" || wait == "1"
		if !served {
			if hold {
				timer := time.NewTimer(pollTimeout)
				defer timer.Stop()
				select {
				case <-ctx.Done():
				case <-timer.C:
				}
			}
			return object{"runs": []object{}}, nil, nil
		}
		var body claimRequest
		if err = readBody(r, &body); err != nil {
			return nil, nil, err
		}
		if err = body.validate(); err != nil {
			return nil, nil, err
		}
		var change <-chan struct{}
		if hold && *body.Free > 0 && database.IsPostgres(h.DB) {
			change = h.Work.Subscribe()
		}
		var scan claimScan
		for {
			out, err := scan.poll(ctx, h, id, body)
			if err != nil {
				return nil, nil, err
			}
			if !hold || *body.Free == 0 || len(out["runs"].([]object)) > 0 || out["jobs"] != nil || change == nil && time.Now().After(deadline) {
				redactions.remember(out)
				return out, nil, nil
			}
			if change != nil {
				if err := waitForQueue(ctx, h, change, start, deadline); err != nil {
					return nil, nil, err
				}
				hold = false
			} else {
				timer := time.NewTimer(min(500*time.Millisecond, time.Until(deadline)))
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, nil, ctx.Err()
				case <-timer.C:
				}
			}
			id, served, err = runners.AuthenticateClaim(ctx, h, r, false)
			if err != nil {
				return nil, nil, err
			}
			if !served {
				return object{"runs": []object{}}, nil, nil
			}
		}
	}
}

func workRoute(h *host.Host, kind workKind, param, action string, redactions *reportRedactions) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		runnerID, err := runners.Authenticate(ctx, h, r, "")
		if err != nil {
			return nil, nil, err
		}
		body := object{}
		if action != "status" {
			if err = readBody(r, &body); err != nil {
				return nil, nil, err
			}
		}
		id := r.PathValue(param)
		redactions.apply(id, kind.run, body)
		out, err := kind.report(ctx, h, runnerID, id, action, body, h.GenerateID)
		if err != nil {
			return nil, nil, err
		}
		if terminal(text(out["status"])) {
			redactions.forget(id, kind.run)
		}
		if kind.run && h.OnRunChanged != nil && action != "status" && action != "lease" && (action != "events" || number(out["accepted"]) > 0 || number(out["duplicates"]) > 0) {
			if err = h.OnRunChanged(ctx, h, id); err != nil {
				return nil, nil, err
			}
		}
		return out, nil, nil
	}
}

func runRoute(h *host.Host, personal bool, action string) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		resolve := h.Permissions
		if personal {
			resolve = h.Person
		}
		permissions, err := resolve(r)
		if err != nil {
			return nil, nil, err
		}
		actor := permissions.Principal().ID
		manage := action == "cancel" || action == "retry"
		if !personal {
			verb := "read"
			if manage {
				verb = "manage"
			}
			if err = permissions.Require(ctx, authorization.ActionAccess("agents.agents", verb)); err != nil {
				return nil, nil, err
			}
		}
		if action == "list" {
			out, err := listRuns(h, r, actor, personal)
			if err != nil {
				return nil, nil, err
			}
			return out["data"], obj(out["meta"]), nil
		}
		id := r.PathValue("runId")
		row, err := lookup(ctx, h.DB, `"ag_runs"`, id, "Run")
		if err != nil {
			return nil, nil, err
		}
		allowed, err := visible(ctx, h, row, actor, personal)
		if err != nil {
			return nil, nil, err
		}
		if !allowed {
			return nil, nil, missing("Run")
		}
		switch action {
		case "detail":
			return result(runDetail(ctx, h.DB, row))
		case "brief":
			return result(runBrief(ctx, h.DB, id))
		case "events":
			out, err := runEvents(ctx, h.DB, r, id)
			if err != nil {
				return nil, nil, err
			}
			return out["data"], obj(out["meta"]), nil
		case "cancel":
			out, err := mutate(ctx, h.DB, func(tx *sql.Tx) (object, error) { return CancelTx(ctx, tx, id, actor) })
			if err == nil && h.OnRunChanged != nil {
				err = h.OnRunChanged(ctx, h, id)
			}
			return result(out, err)
		case "retry":
			source := "runRecord"
			if r.Header.Get("X-Nocobase-Client") == "cli" {
				source = "cli"
			}
			out, err := mutate(ctx, h.DB, func(tx *sql.Tx) (object, error) {
				return retryRun(ctx, tx, h, row, actor, source)
			})
			if err == nil {
				h.Work.Notify()
			}
			return result(out, err)
		}
		return nil, nil, missing("Run")
	}
}

func runnerHistory(h *host.Host, personal bool) endpoint {
	return func(r *http.Request) (any, object, error) {
		ctx := r.Context()
		runnerID, err := runners.Managed(h, r, personal, false)
		if err != nil {
			return nil, nil, err
		}
		resolve := h.Permissions
		if personal {
			resolve = h.Person
		}
		permissions, err := resolve(r)
		if err != nil {
			return nil, nil, err
		}
		actor := permissions.Principal().ID
		stmt := `SELECT r.*, a."name" AS "agent_name", c."title" AS "conversation_title" FROM "ag_runs" r LEFT JOIN "ag_agents" a ON a."id"=r."agent_id" LEFT JOIN "ag_conversations" c ON r."subject_kind"='conversation' AND c."id"=r."subject_id" WHERE r."runner_id"=?`
		args := []any{runnerID}
		if value := r.URL.Query().Get("cursor"); value != "" {
			pos, err := parseCursor(value)
			if err != nil {
				return nil, nil, err
			}
			at, ok := pos["startedAt"]
			if !ok {
				return nil, nil, invalid("Invalid cursor.")
			}
			if at == nil {
				stmt += ` AND r."started_at" IS NULL AND r."id"<?`
				args = append(args, pos["id"])
			} else {
				stmt += ` AND (r."started_at" IS NULL OR r."started_at"<? OR (r."started_at"=? AND r."id"<?))`
				bound := database.UTCDateTime(text(at))
				args = append(args, bound, bound, pos["id"])
			}
		}
		rows, err := query(ctx, h.DB, stmt+` ORDER BY CASE WHEN r."started_at" IS NULL THEN 1 ELSE 0 END,r."started_at" DESC,r."id" DESC`+pageLimit(h.DB, "21"), args...)
		if err != nil {
			return nil, nil, err
		}
		count, err := one(ctx, h.DB, `SELECT COUNT(*) AS "total" FROM "ag_runs" WHERE "runner_id"=?`, runnerID)
		if err != nil {
			return nil, nil, err
		}
		meta := object{"total": count["total"], "nextCursor": nil}
		if len(rows) > 20 {
			rows = rows[:20]
			last := rows[19]
			meta["nextCursor"] = cursor(object{"startedAt": last["started_at"], "id": last["id"]})
		}
		for i, row := range rows {
			out := project(row, "id status started_at finished_at created_at failure_reason tool model")
			out["title"] = first(text(row["agent_name"]), text(row["agent_id"]))
			out["path"] = nil
			if text(row["subject_kind"]) == "conversation" && involved(row, actor) {
				out["path"] = "/chat/" + text(row["subject_id"])
				out["subjectTitle"] = row["conversation_title"]
			}
			if allowed, err := visible(ctx, h, row, actor, false); err != nil {
				return nil, nil, err
			} else if allowed {
				out["failureDetail"] = row["failure_detail"]
			}
			rows[i] = out
		}
		return rows, meta, nil
	}
}

func parsePositive(value any) int {
	n, _ := strconv.Atoi(text(value))
	if n == 0 {
		return number(value)
	}
	return n
}
