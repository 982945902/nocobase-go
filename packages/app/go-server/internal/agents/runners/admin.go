package runners

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nocobase.local/server/internal/agentprotocol"
	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type runner struct {
	public   object
	inactive bool
}

const runnerSelect = `SELECT r."id",r."name",r."hostname",r."os",r."arch",r."version",r."product",r."protocol_version",r."features",r."tools",r."enabled_tools",r."trust",r."owner_user_id",u."name",r."status",r."slots",r."accept_jobs",r."policy",r."last_seen_at",r."created_at",r."updated_at",r."tool_slots",r."load",r."workspace_usage",r."variables",r."quota_usage",r."unavailable_models",r."quota_limits",CASE WHEN u."disabled_at" IS NOT NULL OR u."deleted_at" IS NOT NULL THEN TRUE ELSE FALSE END FROM "ag_runners" r LEFT JOIN "user" u ON u."id"=r."owner_user_id"`

func scanRunner(row interface{ Scan(...any) error }) (runner, error) {
	v := runner{public: object{}}
	var id, name, hostname, os, arch, version, trust, status string
	var created, updated, lastSeen database.UTCDateTime
	var product, owner, ownerName, features, tools, enabled, policy, toolSlots, load, workspaces, variables, usage, marks, limits sql.NullString
	var protocol, slots int
	var jobs bool
	err := row.Scan(&id, &name, &hostname, &os, &arch, &version, &product, &protocol, &features, &tools, &enabled, &trust, &owner, &ownerName, &status, &slots, &jobs, &policy, &lastSeen, &created, &updated, &toolSlots, &load, &workspaces, &variables, &usage, &marks, &limits, &v.inactive)
	if err != nil {
		return v, err
	}
	capacity := mapping(decoded(load))
	toolLoad := object{}
	for k, val := range capacity {
		if mapping(val) != nil {
			toolLoad[k] = val
		}
	}
	v.public = object{"id": id, "name": name, "hostname": hostname, "os": os, "arch": arch, "version": version, "product": nullable(product), "protocolVersion": protocol, "features": array(decoded(features)), "tools": array(decoded(tools)), "enabledTools": selected(decoded(enabled)), "trust": trust, "ownerUserId": nullable(owner), "ownerName": nullable(ownerName), "status": status, "slots": slots, "acceptJobs": jobs, "policy": decoded(policy), "lastSeenAt": optionalTimestamp(lastSeen), "createdAt": created, "updatedAt": updated, "toolSlots": decoded(toolSlots), "toolLoad": nonnilMap(toolLoad), "reportedSlots": capacity["slots"], "globalFree": capacity["free"], "capacitySource": capacity["capacitySource"], "capacityReportedAt": capacity["reportedAt"], "draining": capacity["draining"], "workspaceUsage": decoded(workspaces), "variables": decoded(variables), "quotaUsage": array(decoded(usage)), "unavailableModels": array(decoded(marks)), "quotaLimits": decoded(limits)}
	return v, nil
}

func nonnilMap(v object) any {
	if len(v) == 0 {
		return nil
	}
	return v
}
func getRunner(ctx context.Context, q queryer, id string) (runner, error) {
	v, err := scanRunner(q.QueryRowContext(ctx, runnerSelect+` WHERE r."id"=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = notFound()
	}
	return v, err
}

type access struct {
	user    string
	manager bool
	canUse  bool
}

func actor(h *host.Host, r *http.Request, personal, manage bool) (access, error) {
	var p *authorization.Permissions
	var err error
	if personal {
		p, err = h.Person(r)
	} else {
		p, err = h.Permissions(r)
	}
	if err != nil {
		return access{}, err
	}
	ctx := r.Context()
	resource := "agents.runners"
	if !personal {
		action := "read"
		if manage {
			action = "manage"
		}
		if err = p.Require(ctx, authorization.ActionAccess(resource, action)); err != nil {
			return access{}, err
		}
	}
	manager := !personal && p.Can(ctx, authorization.ActionAccess(resource, "manage"))
	canUse := false
	if !personal && !manager {
		entries := `CAST("model_entries" AS TEXT)`
		if database.IsMySQL(h.DB) {
			entries = `CAST("model_entries" AS CHAR)`
		}
		if database.IsOracle(h.DB) {
			entries = `"model_entries"`
		}
		if err = h.DB.QueryRowContext(ctx, `SELECT CASE WHEN COUNT(*) > 0 THEN 1 ELSE 0 END FROM "ag_agents" WHERE "status"='enabled' AND "archived_at" IS NULL AND "deleted_at" IS NULL AND ("tool" IS NOT NULL OR `+entries+` NOT IN ('[]','null'))`).Scan(&canUse); err != nil {
			return access{}, err
		}
	}
	return access{p.Principal().ID, manager, canUse}, nil
}
func (a access) own(v runner) bool { return v.public["ownerUserId"] == a.user }
func (a access) edit(v runner) bool {
	return a.own(v) || a.manager && (v.inactive || v.public["ownerUserId"] == nil)
}
func (a access) revoke(v runner) bool  { return a.own(v) || a.manager }
func (a access) tools(v runner) bool   { return a.own(v) || a.manager && v.public["trust"] == "team" }
func (a access) machine(v runner) bool { return a.revoke(v) || a.canUse }
func loadManaged(h *host.Host, r *http.Request, personal, manage bool) (runner, access, error) {
	a, err := actor(h, r, personal, manage)
	if err != nil {
		return runner{}, a, err
	}
	runnerID := r.PathValue("runnerId")
	if runnerID == "" {
		runnerID = r.PathValue("id")
	}
	v, err := getRunner(r.Context(), h.DB, runnerID)
	if err == nil && personal && !a.own(v) {
		err = notFound()
	}
	return v, a, err
}

// Managed resolves the runner visible to a personal or settings route.
func Managed(h *host.Host, r *http.Request, personal, manage bool) (string, error) {
	v, _, err := loadManaged(h, r, personal, manage)
	return text(v.public["id"]), err
}

func (s *service) adminRoutes(mux *http.ServeMux, base string, personal bool) {
	route := func(pattern string, manage bool, handler func(http.ResponseWriter, *http.Request, runner, access) error) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			v, a, err := loadManaged(s.h, r, personal, manage)
			if err != nil {
				return err
			}
			return handler(w, r, v, a)
		}))
	}
	mux.HandleFunc("GET "+base, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error { return s.list(w, r, personal) }))
	mux.HandleFunc("GET "+base+"/registrationTokens", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error { return s.listTokens(w, r, personal) }))
	mux.HandleFunc("POST "+base+"/registrationTokens", apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error { return s.createToken(w, r, personal) }))
	route("GET "+base+"/{runnerId}", false, func(w http.ResponseWriter, r *http.Request, v runner, a access) error {
		detail, err := s.summary(r.Context(), v, a, true)
		if err != nil {
			return err
		}
		return data(w, detail)
	})
	route("PATCH "+base+"/{runnerId}", true, func(w http.ResponseWriter, r *http.Request, v runner, a access) error {
		return s.patch(w, r, v, a, personal)
	})
	route("DELETE "+base+"/{runnerId}", true, s.delete)
	route("POST "+base+"/{runnerId}/revoke", true, s.revokeHTTP)
	route("POST "+base+"/{runnerId}/quota/clear", true, s.clearQuota)
	route("GET "+base+"/{runnerId}/work", false, s.work)
	route("GET "+base+"/{runnerId}/workspaces", false, s.workspaces)
}

func forbidden(message string) error {
	return fail(apierror.PermissionDenied, "PERMISSION_DENIED", message)
}
func pageOf(r *http.Request) (int, int, error) {
	page, size := 1, 50
	for key, dest := range map[string]*int{"page": &page, "pageSize": &size} {
		if raw := r.URL.Query().Get(key); raw != "" {
			i, err := strconv.Atoi(raw)
			if err != nil || i < 1 || i > 100000000 {
				return 0, 0, invalid("Invalid " + key + ".")
			}
			*dest = i
		}
	}
	if size > 100 {
		return 0, 0, invalid("Invalid pageSize.")
	}
	return page, size, nil
}

func limitsOf(v object) ([]string, any, any, error) {
	raw, provided := v["enabledTools"]
	enabled := defaultRegistrationTools
	if provided && raw == nil {
		enabled = nativeTools
	} else if provided {
		entries, ok := raw.([]any)
		if !ok || len(entries) > len(catalogTools) {
			return nil, nil, nil, invalid("enabledTools must be an array or null.")
		}
		for _, tool := range entries {
			if !slices.Contains(catalogTools, text(tool)) {
				return nil, nil, nil, invalid("Invalid coding tool.")
			}
		}
		enabled = selected(entries)
	}
	slots, toolSlots := v["slots"], v["toolSlots"]
	if slots != nil {
		i, ok := integer(slots)
		if !ok || i < 1 || i > 64 {
			return nil, nil, nil, invalid("slots must be from 1 to 64.")
		}
		slots = i
	}
	if toolSlots != nil {
		m := mapping(toolSlots)
		if m == nil {
			return nil, nil, nil, invalid("toolSlots must be an object or null.")
		}
		for tool, value := range m {
			i, ok := integer(value)
			if !slices.Contains(catalogTools, tool) || !ok || i < 1 || i > 64 {
				return nil, nil, nil, invalid("Each tool slot limit must be from 1 to 64.")
			}
		}
		toolSlots = nonnilMap(m)
	}
	return enabled, slots, toolSlots, nil
}

func (s *service) createToken(w http.ResponseWriter, r *http.Request, personal bool) error {
	a, err := actor(s.h, r, personal, true)
	if err != nil {
		return err
	}
	body, err := input(w, r)
	if err != nil {
		return err
	}
	for key := range body {
		if !slices.Contains([]string{"trust", "enabledTools", "slots", "toolSlots"}, key) {
			return invalid("Unknown registration token field: " + key)
		}
	}
	trust := "ownerOnly"
	if raw, present := body["trust"]; present {
		trust = text(raw)
	}
	if entries, ok := body["enabledTools"].([]any); ok && len(entries) == 0 {
		return invalid("Select at least one coding tool.")
	}
	if trust != "ownerOnly" && trust != "team" {
		return invalid("Invalid runner trust.")
	}
	if personal && trust == "team" {
		return forbidden("A personal runner must use ownerOnly trust.")
	}
	enabled, slots, toolSlots, err := limitsOf(body)
	if err != nil {
		return err
	}
	tokenID, err := s.generateID()
	if err != nil {
		return err
	}
	created, err := createRegistrationToken(r.Context(), s.h.DB, tokenID, sql.NullString{String: a.user, Valid: true}, trust, enabled, slots, toolSlots)
	if err != nil {
		return err
	}
	return send(w, http.StatusCreated, object{"data": object{"id": tokenID, "token": created.Token, "trust": created.Trust, "enabledTools": created.EnabledTools, "slots": slots, "toolSlots": toolSlots, "expiresAt": created.ExpiresAt}})
}

func (s *service) listTokens(w http.ResponseWriter, r *http.Request, personal bool) error {
	a, err := actor(s.h, r, personal, false)
	if err != nil {
		return err
	}
	page, size, err := pageOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	where := ` WHERE "used_at" IS NULL AND "expires_at">?`
	args := []any{database.UTCDateTime(nowText())}
	if personal {
		where += ` AND "created_by_id"=?`
		args = append(args, a.user)
	}
	var total int
	if err = s.h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_registration_tokens"`+where, args...).Scan(&total); err != nil {
		return err
	}
	offset := (page - 1) * size
	pagination := ` LIMIT ? OFFSET ?`
	if database.IsOracle(s.h.DB) {
		pagination = ` OFFSET ? ROWS FETCH NEXT ? ROWS ONLY`
		args = append(args, offset, size)
	} else {
		args = append(args, size, offset)
	}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","created_by_id","trust","enabled_tools","slots","tool_slots","created_at","expires_at" FROM "ag_registration_tokens"`+where+` ORDER BY "id" DESC`+pagination, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []object{}
	for rows.Next() {
		var id, trust string
		var created, expires database.UTCDateTime
		var owner, enabled, toolSlots sql.NullString
		var slots sql.NullInt64
		if err = rows.Scan(&id, &owner, &trust, &enabled, &slots, &toolSlots, &created, &expires); err != nil {
			return err
		}
		var count any
		if slots.Valid {
			count = slots.Int64
		}
		result = append(result, object{"id": id, "createdById": nullable(owner), "trust": trust, "enabledTools": decoded(enabled), "slots": count, "toolSlots": decoded(toolSlots), "createdAt": created, "expiresAt": expires})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return send(w, http.StatusOK, object{"data": result, "meta": object{"total": total, "page": page, "pageSize": size}})
}

func (s *service) list(w http.ResponseWriter, r *http.Request, personal bool) error {
	a, err := actor(s.h, r, personal, false)
	if err != nil {
		return err
	}
	ctx := r.Context()
	query := runnerSelect
	args := []any{}
	if personal {
		query += ` WHERE r."owner_user_id"=?`
		args = append(args, a.user)
	}
	rows, err := s.h.DB.QueryContext(ctx, query+` ORDER BY r."name",r."id"`, args...)
	if err != nil {
		return err
	}
	runners := []runner{}
	for rows.Next() {
		v, err := scanRunner(rows)
		if err != nil {
			rows.Close()
			return err
		}
		runners = append(runners, v)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	result := []object{}
	for _, v := range runners {
		summary, err := s.summary(ctx, v, a, false)
		if err != nil {
			return err
		}
		result = append(result, summary)
	}
	return send(w, http.StatusOK, object{"data": result, "meta": object{"total": len(result)}})
}

func (s *service) summary(ctx context.Context, v runner, a access, detail bool) (object, error) {
	p := v.public
	runnerID := p["id"]
	countByTool := object{}
	var runs, jobs int
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "tool",COUNT(*) FROM "ag_runs" WHERE "runner_id"=? AND "status" IN ('dispatched','running') GROUP BY "tool"`, runnerID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tool sql.NullString
		var n int
		if err = rows.Scan(&tool, &n); err != nil {
			rows.Close()
			return nil, err
		}
		runs += n
		if tool.Valid {
			countByTool[tool.String] = n
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err = s.h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_jobs" WHERE "runner_id"=? AND "status" IN ('dispatched','running')`, runnerID).Scan(&jobs); err != nil {
		return nil, err
	}
	takes, err := s.takes(ctx, p)
	if err != nil {
		return nil, err
	}
	p["activeRuns"], p["activeJobs"], p["activeByTool"], p["takes"] = runs, jobs, countByTool, takes
	p["canManage"], p["canManageTools"], p["canChangeTrust"], p["canRevoke"], p["canClearQuota"] = a.edit(v), a.tools(v), a.edit(v), a.revoke(v), a.revoke(v)
	upgrades := distribution.Upgrade(s.h, text(p["product"]), text(p["os"])+"-"+text(p["arch"]), text(p["version"]), cleanFeatures(p["features"]))
	p["updateVersion"] = mapping(upgrades["upgrade"])["latestVersion"]
	if p["updateVersion"] == nil {
		p["updateVersion"] = mapping(upgrades["npmUpgrade"])["latestVersion"]
	}
	totals, workspaceRows := workspaceTotals(p["workspaceUsage"])
	if totals != nil {
		usage := object{}
		for k, value := range totals {
			usage[k] = value
		}
		usage["workspaces"] = workspaceRows
		p["workspaceUsage"] = usage
	}
	p["canSeeMachine"] = a.machine(v)
	if !a.machine(v) {
		p["hostname"] = nil
		for _, entry := range array(p["tools"]) {
			delete(mapping(entry), "path")
		}
		if usage := mapping(p["workspaceUsage"]); usage != nil {
			usage["workspaces"] = []any{}
		}
	}
	if detail {
		var recent int
		if err = s.h.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "ag_runs" WHERE "runner_id"=?`, runnerID).Scan(&recent); err != nil {
			return nil, err
		}
		p["recentRunsCount"], p["requiredProtocol"], p["offersJobs"] = recent, object{"min": 3, "max": 18}, true
		return p, nil
	}
	out := object{}
	for _, key := range strings.Fields("id name hostname os arch version product enabledTools trust ownerUserId ownerName status slots reportedSlots capacitySource capacityReportedAt toolLoad toolSlots activeRuns activeJobs activeByTool lastSeenAt draining canManage canManageTools canChangeTrust canRevoke updateVersion quotaLimits") {
		out[key] = p[key]
	}
	tools := []object{}
	for _, entry := range array(p["tools"]) {
		t := mapping(entry)
		tools = append(tools, object{"kind": t["kind"], "version": t["version"], "authenticated": t["authenticated"]})
	}
	out["tools"], out["takes"], out["takesCount"] = tools, takes[:min(3, len(takes))], len(takes)
	out["workspaceUsage"] = totals
	for _, field := range []string{"unavailableModels", "quotaUsage"} {
		filtered := []any{}
		for _, entry := range array(p[field]) {
			v := mapping(entry)
			resets := text(v["resetsAt"])
			reset, parseErr := time.Parse(time.RFC3339Nano, resets)
			if (field != "unavailableModels" || v["reason"] == "toolQuota") && (resets == "" || parseErr == nil && reset.After(time.Now())) {
				filtered = append(filtered, entry)
			}
		}
		out[field] = filtered
	}
	return out, nil
}

func (s *service) takes(ctx context.Context, p object) ([]object, error) {
	result := []object{}
	disk := mapping(mapping(p["workspaceUsage"])["disk"])
	if threshold, ok := integer(disk["minFreeBytes"]); ok {
		if free, present := integer(disk["freeBytes"]); present && free < threshold {
			return result, nil
		}
	}
	report := ToolReport{Enabled: p["enabledTools"], Tools: array(p["tools"]), Unavailable: array(p["unavailableModels"]), Limits: mapping(p["quotaLimits"]), Usage: array(p["quotaUsage"])}
	if len(report.Tools) == 0 {
		return result, nil
	}
	rows, err := s.h.DB.QueryContext(ctx, `SELECT "id","name","model_entries","tool","model" FROM "ag_agents" WHERE "status"='enabled' AND "archived_at" IS NULL AND "deleted_at" IS NULL ORDER BY "name","id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	for rows.Next() {
		var id, name string
		var entries, legacyTool, legacyModel sql.NullString
		if err = rows.Scan(&id, &name, &entries, &legacyTool, &legacyModel); err != nil {
			return nil, err
		}
		if !PolicyMatches(mapping(p["policy"])["agents"], id, name) {
			continue
		}
		models := array(decoded(entries))
		if len(models) == 0 && legacyTool.Valid {
			models = []any{object{"tool": legacyTool.String, "model": nullable(legacyModel)}}
		}
		for _, entry := range models {
			choice := mapping(entry)
			tool := text(choice["tool"])
			if report.Match(tool, text(choice["model"]), now) != nil {
				result = append(result, object{"id": id, "name": name})
				break
			}
		}
	}
	return result, rows.Err()
}

var releaseSuffix = regexp.MustCompile(`-(?:\d{8}|latest)$`)

func normalizeModel(tool, model string) string {
	if !slices.Contains(nativeTools, tool) {
		return model
	}
	return releaseSuffix.ReplaceAllString(strings.TrimSpace(model), "")
}

func (r ToolReport) blocked(tool, model string, now time.Time) bool {
	for _, value := range r.Unavailable {
		mark := mapping(value)
		if model != "" && mark["tool"] == tool && mark["reason"] != "toolQuota" && mark["model"] == model {
			return true
		}
	}
	return QuotaBlocksModel(tool, model, r.Unavailable, r.Limits, r.Usage, now)
}

func matchesQuotaTarget(tool, model, scope, target string) bool {
	if tool == "antigravity" {
		family := strings.ToLower(model)
		if i := strings.IndexAny(family, "-_ "); i >= 0 {
			family = family[:i]
		}
		switch family {
		case "gemini":
			return scope == "provider" && target == "gemini"
		case "claude", "gpt":
			return scope == "provider" && target == "3p"
		}
		return scope == "model" && target == model
	}
	provider, _, _ := strings.Cut(model, "/")
	return scope == "tool" || model != "" && (scope == "model" && model == target || scope == "provider" && provider == target)
}

// QuotaBlocksModel reports whether the runner has exhausted an applicable quota window or reached its ceiling.
func QuotaBlocksModel(tool, model string, marks []any, limits map[string]any, usage []any, now time.Time) bool {
	model = normalizeModel(tool, model)
	matches := func(scope, target string) bool { return matchesQuotaTarget(tool, model, scope, target) }
	current := func(v object) bool {
		resets := text(v["resetsAt"])
		if resets == "" {
			return true
		}
		return agentprotocol.QuotaTime(resets).After(now)
	}
	for _, value := range marks {
		mark := mapping(value)
		if mark["tool"] == tool && mark["reason"] == "toolQuota" && current(mark) && matches(text(nonnil(mark["scope"], "model")), text(mark["model"])) {
			return true
		}
	}
	if limit, ok := limits[tool].(float64); ok {
		for _, value := range usage {
			sample := mapping(value)
			used, present := sample["usedPercent"].(float64)
			if sample["tool"] == tool && present && used >= limit && current(sample) && matches(text(sample["scope"]), text(sample["target"])) {
				return true
			}
		}
	}
	return false
}

func (s *service) work(w http.ResponseWriter, r *http.Request, v runner, a access) error {
	ctx := r.Context()
	runnerID := v.public["id"]
	rows, err := s.h.DB.QueryContext(ctx, `SELECT run."id",'run',COALESCE(agent."name",run."agent_id"),run."status",COALESCE(run."started_at",run."dispatched_at"),run."subject_kind",run."subject_id",c."title",run."failure_reason",run."created_at" FROM "ag_runs" run LEFT JOIN "ag_agents" agent ON agent."id"=run."agent_id" LEFT JOIN "ag_conversations" c ON run."subject_kind"='conversation' AND c."id"=run."subject_id" AND c."user_id"=? WHERE run."runner_id"=? AND run."status" IN ('dispatched','running') UNION ALL SELECT "id",'job',COALESCE("title","kind"),"status",COALESCE("started_at","dispatched_at"),NULL,NULL,NULL,NULL,"created_at" FROM "ag_jobs" WHERE "runner_id"=? AND "status" IN ('dispatched','running') ORDER BY 2 DESC,10,1`, a.user, runnerID, runnerID)
	if err != nil {
		return err
	}
	type held struct {
		id, kind, title, status                         string
		started, created                                database.UTCDateTime
		subjectKind, subjectID, titleOfSubject, failure sql.NullString
	}
	var items []held
	for rows.Next() {
		var item held
		if err = rows.Scan(&item.id, &item.kind, &item.title, &item.status, &item.started, &item.subjectKind, &item.subjectID, &item.titleOfSubject, &item.failure, &item.created); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	result := []object{}
	for _, item := range items {
		view := object{"id": item.id, "kind": item.kind, "title": item.title, "status": item.status, "startedAt": optionalTimestamp(item.started), "path": nil}
		if item.kind == "run" {
			view["failureReason"], view["subjectLabel"] = nullable(item.failure), nil
			if item.subjectKind.String == "conversation" {
				view["subjectLabel"] = "Another conversation"
				if item.titleOfSubject.Valid {
					title := item.titleOfSubject.String
					if title == "" {
						title = "Untitled"
					}
					view["subjectLabel"] = "Conversation: " + title
					view["path"] = "?chat=" + url.QueryEscape(item.subjectID.String)
				}
			}
		}
		result = append(result, view)
	}
	return send(w, http.StatusOK, object{"data": result, "meta": object{"total": len(result)}})
}

func (s *service) delete(w http.ResponseWriter, r *http.Request, v runner, a access) error {
	if !a.revoke(v) {
		return forbidden("Only the runner's owner or a manager may delete it.")
	}
	if v.public["status"] != "revoked" {
		return fail(apierror.FailedPrecondition, "RUNNER_NOT_REVOKED", "Revoke the runner before deleting it.")
	}
	if _, err := s.h.DB.ExecContext(r.Context(), `DELETE FROM "ag_runners" WHERE "id"=? AND "status"='revoked'`, v.public["id"]); err != nil {
		return err
	}
	s.changed(r.Context(), text(v.public["id"]))
	w.WriteHeader(http.StatusNoContent)
	return nil
}
func (s *service) revokeHTTP(w http.ResponseWriter, r *http.Request, v runner, a access) error {
	if !a.revoke(v) {
		return forbidden("Only the runner's owner or a manager may revoke it.")
	}
	ctx := r.Context()
	runnerID := text(v.public["id"])
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = revokeRecord(ctx, tx, runnerID, nowText()); err != nil {
		return err
	}
	var notice host.Event
	if a.user != "" && !a.own(v) && text(v.public["ownerUserId"]) != "" && s.h.Events.Listening("notice") {
		notice, err = revokeNotice(ctx, tx, v.public, a.user)
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if notice.Notice != nil {
		s.h.Events.Emit(notice)
	}
	if s.revoke != nil {
		if err = s.revoke(ctx, s.h, runnerID); err != nil {
			return err
		}
	}
	saved, err := getRunner(ctx, s.h.DB, runnerID)
	if err != nil {
		return err
	}
	s.changed(ctx, runnerID)
	return data(w, saved.public)
}

func (s *service) patch(w http.ResponseWriter, r *http.Request, v runner, a access, personal bool) error {
	body, err := input(w, r)
	if err != nil {
		return err
	}
	enabled, slots, toolSlots, err := limitsOf(body)
	if err != nil {
		return err
	}
	if !a.edit(v) {
		for key := range body {
			if key != "enabledTools" && key != "redetectTools" || !a.tools(v) {
				return forbidden("Only the runner's owner may change these settings.")
			}
		}
		if !a.tools(v) {
			return forbidden("Only the runner's owner may change these settings.")
		}
	}
	if raw, ok := body["trust"]; ok {
		trust := text(raw)
		if trust != "team" && trust != "ownerOnly" {
			return invalid("Invalid runner trust.")
		}
		if personal && trust == "team" {
			return forbidden("A personal runner must use ownerOnly trust.")
		}
	}
	if raw, ok := body["name"]; ok {
		name := strings.TrimSpace(text(raw))
		if name == "" || len(name) > 200 {
			return invalid("Invalid runner name.")
		}
		body["name"] = name
	}
	for key := range body {
		if !slices.Contains([]string{"name", "trust", "slots", "toolSlots", "enabledTools", "redetectTools", "acceptJobs", "quotaLimits", "quotaLimitsPatch"}, key) {
			return invalid("Unknown runner settings field: " + key)
		}
	}
	if raw, ok := body["acceptJobs"]; ok {
		if _, ok := raw.(bool); !ok {
			return invalid("acceptJobs must be a boolean.")
		}
	}
	if raw, ok := body["redetectTools"]; ok {
		if _, ok := raw.(bool); !ok {
			return invalid("redetectTools must be a boolean.")
		}
	}
	if _, ok := body["slots"]; ok && slots == nil {
		return invalid("slots must be from 1 to 64.")
	}
	_, replace := body["quotaLimits"]
	_, merge := body["quotaLimitsPatch"]
	if replace && merge {
		return invalid("Use either quotaLimits or quotaLimitsPatch.")
	}
	ctx := r.Context()
	runnerID := text(v.public["id"])
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "updated_at"=? WHERE "id"=?`, database.UTCDateTime(nowText()), runnerID); err != nil {
		return err
	}
	current, err := getRunner(ctx, tx, runnerID)
	if err != nil {
		return err
	}
	p := current.public
	fields, args := []string{}, []any{}
	add := func(column string, value any) {
		fields = append(fields, `"`+column+`"=?`)
		args = append(args, value)
	}
	for key, column := range map[string]string{"name": "name", "trust": "trust", "acceptJobs": "accept_jobs"} {
		if value, ok := body[key]; ok {
			add(column, value)
		}
	}
	if slots != nil {
		add("slots", slots)
	}
	if _, ok := body["toolSlots"]; ok {
		add("tool_slots", jsonValue(toolSlots))
	}
	redetect := body["redetectTools"] == true
	if _, ok := body["enabledTools"]; ok {
		next := selected(body["enabledTools"])
		previous := p["enabledTools"].([]string)
		for _, tool := range next {
			redetect = redetect || !slices.Contains(previous, tool)
		}
		add("enabled_tools", jsonValue(enabled))
		stillEnabled := []string{}
		for _, tool := range next {
			if slices.Contains(previous, tool) {
				stillEnabled = append(stillEnabled, tool)
			}
		}
		add("tools", jsonValue(reported(p["tools"], stillEnabled)))
	}
	if replace || merge {
		value := body["quotaLimits"]
		if value != nil && mapping(value) == nil {
			return invalid("quotaLimits must be an object or null.")
		}
		if merge {
			part := mapping(body["quotaLimitsPatch"])
			if part == nil {
				return invalid("quotaLimitsPatch must be an object.")
			}
			current := mapping(p["quotaLimits"])
			if current == nil {
				current = object{}
			}
			for tool, limit := range part {
				if !slices.Contains(catalogTools, tool) {
					return invalid("Invalid quota coding tool.")
				}
				if limit == nil {
					delete(current, tool)
				} else {
					current[tool] = limit
				}
			}
			value = nonnilMap(current)
		}
		for tool, limit := range mapping(value) {
			n, ok := integer(limit)
			if !slices.Contains(catalogTools, tool) || !ok || n < 1 || n > 100 {
				return invalid("Quota limits must be from 1 to 100.")
			}
		}
		add("quota_limits", jsonValue(value))
		fields = append(fields, `"quota_revision"="quota_revision"+1`)
	}
	if len(fields) > 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET `+strings.Join(fields, ",")+` WHERE "id"=?`, append(args, runnerID)...); err != nil {
			return err
		}
	}
	saved, err := getRunner(ctx, tx, runnerID)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if redetect {
		toolDetections.Store(runnerID, true)
	}
	s.changed(ctx, runnerID)
	return data(w, saved.public)
}

func (s *service) clearQuota(w http.ResponseWriter, r *http.Request, v runner, a access) error {
	if !a.revoke(v) {
		return forbidden("Only the runner's owner or a manager may clear quota.")
	}
	body, err := input(w, r)
	if err != nil {
		return err
	}
	for key := range body {
		if !slices.Contains([]string{"tool", "scope", "target", "window"}, key) {
			return invalid("Unknown quota field: " + key)
		}
	}
	tool, scope, target, window := text(body["tool"]), text(body["scope"]), text(body["target"]), text(body["window"])
	if _, ok := body["target"].(string); !ok || !slices.Contains(catalogTools, tool) || len(target) > 200 || !slices.Contains([]string{"tool", "provider", "model"}, scope) {
		return invalid("Invalid quota target.")
	}
	if _, present := body["window"]; present && (window == "" || len(window) > 100) {
		return invalid("Invalid quota window.")
	}
	ctx := r.Context()
	runnerID := text(v.public["id"])
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "quota_revision"="quota_revision" WHERE "id"=?`, runnerID); err != nil {
		return err
	}
	current, err := getRunner(ctx, tx, runnerID)
	if err != nil {
		return err
	}
	selected := func(entry object, scopeOf, targetOf, windowOf string) bool {
		return entry["tool"] == tool && scopeOf == scope && targetOf == target && (window == "" || windowOf == window)
	}
	marks, usage := []any{}, []any{}
	var cleared []object
	oldMarks, oldUsage := array(current.public["unavailableModels"]), array(current.public["quotaUsage"])
	for _, value := range oldMarks {
		entry := mapping(value)
		if entry["reason"] != "toolQuota" || !selected(entry, text(nonnil(entry["scope"], "model")), text(entry["model"]), text(nonnil(entry["window"], "account"))) {
			marks = append(marks, value)
		} else if s.h.Events.Listening("notice.cleared") {
			cleared = append(cleared, entry)
		}
	}
	for _, value := range oldUsage {
		entry := mapping(value)
		if !selected(entry, text(entry["scope"]), text(entry["target"]), text(entry["window"])) {
			usage = append(usage, value)
		}
	}
	if len(marks) != len(oldMarks) || len(usage) != len(oldUsage) {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "unavailable_models"=?,"quota_usage"=?,"quota_revision"="quota_revision"+1 WHERE "id"=?`, jsonValue(marks), jsonValue(usage), runnerID); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		s.changed(ctx, runnerID)
		for _, mark := range cleared {
			s.h.Events.Emit(quotaCleared(current.public, mark))
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
