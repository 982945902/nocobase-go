package runners

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"

	"nocobase.local/server/internal/agents/distribution"
	"nocobase.local/server/internal/database"
)

var reporting = object{"intervalMs": 3600000, "decisions": true}

func compatibility(protocol int) object {
	message := fmt.Sprintf("This runner speaks protocol %d; this application needs 3 to 18. Update the runner (nocobase-runner update).", protocol)
	if protocol > 18 {
		message = fmt.Sprintf("This runner speaks protocol %d, newer than this application (3 to 18); install the runner it serves.", protocol)
	}
	return object{"status": "upgradeRequired", "runnerProtocolVersion": protocol, "minProtocolVersion": 3, "protocolVersion": 18, "message": message}
}

func (s *service) heartbeat(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	identity, err := authenticate(ctx, s.h, r, "", true)
	if err != nil {
		return err
	}
	runnerID := identity.id
	current, err := getRunner(ctx, s.h.DB, runnerID)
	if err != nil {
		return err
	}
	strict := current.public["status"] != "upgrade_required"
	body, err := input(w, r)
	if err != nil {
		return err
	}
	if !strict {
		version := text(body["version"])
		if len(version) > 64 {
			version = version[:64]
		}
		load := mapping(body["load"])
		counts := object{"slots": float64(0), "free": float64(0)}
		for key := range counts {
			if n, ok := integer(load[key]); ok && n >= 0 {
				counts[key] = load[key]
			}
		}
		reports := object{"version": version, "features": body["features"], "tools": body["tools"], "active": knownEntries(body["active"], validHeld("runId")), "load": counts}
		if jobs, ok := body["jobs"].([]any); ok {
			reports["jobs"] = knownEntries(jobs, validHeld("jobId"))
		}
		if validPolicy(body["policy"]) {
			reports["policy"] = body["policy"]
		}
		body = reports
	}
	if err = validateReport(body, strict); err != nil {
		return err
	}
	if _, ok := body["active"].([]any); !ok {
		return invalid("active must be an array.")
	}
	if jobs, present := body["jobs"]; present {
		if _, ok := jobs.([]any); !ok {
			return invalid("jobs must be an array.")
		}
	}
	load := mapping(body["load"])
	if !validLoad(load) {
		return invalid("A valid capacity load is required.")
	}
	if source, present := load["capacitySource"]; present && !slices.Contains([]string{"online", "legacyLocal"}, text(source)) {
		return invalid("Unknown capacity source.")
	}
	if draining, present := load["draining"]; present && !slices.Contains([]string{"updatePending", "pruning", "diskLow"}, text(draining)) {
		return invalid("Unknown runner draining reason.")
	}
	if raw, present := load["tools"]; present && mapping(raw) == nil {
		return invalid("Invalid coding tool capacity.")
	}
	for tool, raw := range mapping(load["tools"]) {
		if !slices.Contains(catalogTools, tool) || !validLoad(mapping(raw)) {
			return invalid("Invalid coding tool capacity.")
		}
	}
	for key, idKey := range map[string]string{"active": "runId", "jobs": "jobId"} {
		for _, entry := range array(body[key]) {
			if !validHeld(idKey)(entry) {
				return invalid("Invalid held work identifier.")
			}
		}
	}
	if disk, present := body["disk"]; present && disk != nil {
		if err = validDisk(disk); err != nil {
			return err
		}
	}
	now := nowText()
	features := cleanFeatures(body["features"])
	storedLoad := object{"slots": load["slots"], "free": load["free"], "reportedAt": now}
	for k, v := range mapping(load["tools"]) {
		sample := mapping(v)
		storedLoad[k] = object{"slots": sample["slots"], "free": sample["free"]}
	}
	for _, key := range []string{"capacitySource", "draining"} {
		if value, ok := load[key]; ok {
			storedLoad[key] = value
		}
	}
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "last_seen_at"=? WHERE "id"=? AND "status"<>'revoked'`, database.UTCDateTime(now), runnerID); err != nil {
		return err
	}
	current, err = getRunner(ctx, tx, runnerID)
	if err != nil {
		return err
	}
	if current.public["status"] == "revoked" {
		return revoked()
	}
	tools := reported(body["tools"], selected(current.public["enabledTools"]))
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "version"=?,"product"=?,"features"=?,"tools"=?,"policy"=?,"variables"=?,"load"=? WHERE "id"=?`, body["version"], body["product"], jsonValue(features), jsonValue(tools), jsonValue(body["policy"]), jsonValue(body["variables"]), jsonValue(storedLoad), runnerID); err != nil {
		return err
	}
	marks := array(current.public["unavailableModels"])
	kept := make([]any, 0, len(marks))
	for _, entry := range marks {
		mark := mapping(entry)
		if mark["reason"] == "toolQuota" || reflect.DeepEqual(modelIDs(tools, text(mark["tool"])), sortedStrings(mark["reported"])) {
			kept = append(kept, entry)
		}
	}
	changed := len(kept) != len(marks) || heartbeatChanged(current.public, body, storedLoad, features, tools)
	if len(kept) != len(marks) {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "unavailable_models"=?,"quota_revision"="quota_revision"+1 WHERE "id"=?`, jsonValue(kept), runnerID); err != nil {
			return err
		}
	}
	if disk, present := body["disk"]; present {
		usage := mapping(current.public["workspaceUsage"])
		if usage == nil {
			usage = object{"measuredAt": nil, "count": 0, "unpushedCount": 0, "workspaces": []any{}}
		}
		usage["disk"], usage["diskMeasuredAt"] = normalizeDisk(disk), now
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "workspace_usage"=? WHERE "id"=?`, jsonValue(usage), runnerID); err != nil {
			return err
		}
	}
	if err = syncReportedTools(ctx, tx, tools); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.changed(ctx, runnerID)
	}
	runState, err := s.reconcile(ctx, runnerID, strict, `"ag_runs"`, "runId", array(body["active"]))
	if err != nil {
		return err
	}
	out := object{"ok": true, "serverTime": now, "protocolVersion": 18, "capacity": object{"slots": current.public["slots"], "toolSlots": nonnil(current.public["toolSlots"], object{})}, "cancelRequested": runState["cancelRequested"], "release": runState["release"]}
	if jobs, present := body["jobs"]; present {
		out["jobs"], err = s.reconcile(ctx, runnerID, strict, `"ag_jobs"`, "jobId", array(jobs))
		if err != nil {
			return err
		}
	}
	for k, v := range distribution.Upgrade(s.h, text(body["product"]), text(current.public["os"])+"-"+text(current.public["arch"]), text(body["version"]), features) {
		out[k] = v
	}
	if strict {
		out["gzipRequests"] = true
		out["enabledTools"] = selected(current.public["enabledTools"])
		out["detectTools"] = s.takeDetection(runnerID)
		out["workspaces"] = reporting
		if slices.Contains(features, "diagnostics") {
			if d := diagnostics.take(s.h, runnerID); d != nil {
				out["diagnostics"] = d
			}
		}
	} else {
		out["compatibility"] = compatibility(current.public["protocolVersion"].(int))
	}
	return data(w, out)
}

func heartbeatChanged(current, body, load object, features []string, tools []any) bool {
	if current["reportedSlots"] != load["slots"] || current["capacitySource"] != load["capacitySource"] || current["version"] != body["version"] || current["product"] != body["product"] {
		return true
	}
	previous := mapping(current["toolLoad"])
	for _, tool := range catalogTools {
		if mapping(previous[tool])["slots"] != mapping(load[tool])["slots"] {
			return true
		}
	}
	old := array(current["features"])
	if len(old) != len(features) {
		return true
	}
	for i, feature := range features {
		if old[i] != feature {
			return true
		}
	}
	if raw, ok := body["disk"]; ok && diskMoved(mapping(mapping(current["workspaceUsage"])["disk"]), mapping(raw)) {
		return true
	}
	return !reflect.DeepEqual(current["tools"], tools) || !reflect.DeepEqual(current["policy"], body["policy"]) || !reflect.DeepEqual(current["variables"], body["variables"])
}

func diskMoved(before, after object) bool {
	if before == nil || after == nil {
		return (before == nil) != (after == nil)
	}
	if before["totalBytes"] != after["totalBytes"] || before["minFreeBytes"] != after["minFreeBytes"] {
		return true
	}
	prev, _ := integer(before["freeBytes"])
	next, _ := integer(after["freeBytes"])
	threshold, _ := integer(after["minFreeBytes"])
	return (prev < threshold) != (next < threshold) || max(prev, next)-min(prev, next) >= 1<<30
}

func validLoad(load object) bool {
	slots, hasSlots := integer(load["slots"])
	free, hasFree := integer(load["free"])
	return hasSlots && hasFree && slots >= 0 && free >= 0
}

func validHeld(idKey string) func(any) bool {
	return func(v any) bool {
		entry := mapping(v)
		if _, ok := entry[idKey].(string); !ok {
			return false
		}
		if pid, present := entry["pid"]; present {
			if _, ok := integer(pid); !ok {
				return false
			}
		}
		if at, present := entry["startedAt"]; present {
			if _, ok := at.(string); !ok {
				return false
			}
		}
		return true
	}
}
func sortedStrings(v any) []string {
	out := []string{}
	for _, entry := range array(v) {
		out = append(out, text(entry))
	}
	slices.Sort(out)
	return out
}
func modelIDs(tools []any, kind string) []string {
	result := []string{}
	for _, entry := range tools {
		tool := mapping(entry)
		if tool["kind"] != kind {
			continue
		}
		for _, item := range array(tool["models"]) {
			if name := normalizeModel(kind, text(mapping(item)["id"])); name != "" && !slices.Contains(result, name) {
				result = append(result, name)
			}
		}
	}
	slices.Sort(result)
	return result
}

func (s *service) reconcile(ctx context.Context, runnerID string, supported bool, table, key string, items []any) (object, error) {
	cancel, release := []string{}, []string{}
	for _, item := range items {
		id := text(mapping(item)[key])
		if !supported {
			release = append(release, id)
			continue
		}
		var cancellation sql.NullString
		err := s.h.DB.QueryRowContext(ctx, `SELECT "cancel_requested_at" FROM `+table+` WHERE "id"=? AND "runner_id"=? AND "status" IN ('dispatched','running')`, id, runnerID).Scan(&cancellation)
		if errors.Is(err, sql.ErrNoRows) {
			release = append(release, id)
			continue
		}
		if err != nil {
			return nil, err
		}
		if cancellation.Valid {
			cancel = append(cancel, id)
		}
	}
	return object{"cancelRequested": cancel, "release": release}, nil
}

func validDisk(v any) error {
	disk := mapping(v)
	for _, key := range []string{"freeBytes", "totalBytes", "minFreeBytes"} {
		if disk[key] == nil && key == "minFreeBytes" {
			continue
		}
		if n, ok := integer(disk[key]); !ok || n < 0 {
			return invalid("Invalid workspace disk measurement.")
		}
	}
	return nil
}
func normalizeDisk(v any) any {
	if v == nil {
		return nil
	}
	d := mapping(v)
	return object{"freeBytes": d["freeBytes"], "totalBytes": d["totalBytes"], "minFreeBytes": d["minFreeBytes"]}
}

func (s *service) reportWorkspaces(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	runnerID, err := Authenticate(ctx, s.h, r, "")
	if err != nil {
		return err
	}
	body, err := input(w, r)
	if err != nil {
		return err
	}
	reports, ok := body["workspaces"].([]any)
	if !ok || len(reports) > 1000 {
		return invalid("workspaces must be an array of at most 1000 directories.")
	}
	modern := false
	if directories, present := body["directories"]; present {
		modern = true
		reports, ok = directories.([]any)
		if !ok || len(reports) > 1000 {
			return invalid("directories must be an array of at most 1000 directories.")
		}
	}
	reportID := text(body["reportId"])
	if _, present := body["reportId"]; present != modern || present && (reportID == "" || len(reportID) > 64) {
		return invalid("Directory reports require a valid report ID.")
	}
	if flag, present := body["diagnostics"]; present {
		if _, ok := flag.(bool); !ok {
			return invalid("diagnostics must be a boolean.")
		}
	}
	if disk, present := body["disk"]; present {
		if err = validDisk(disk); err != nil {
			return err
		}
	}
	out := object{"remove": []string{}, "keep": []string{}}
	if body["diagnostics"] == true {
		out["reporting"] = reporting
		if !modern {
			return data(w, out)
		}
	}
	uniquePaths := map[string]bool{}
	for _, item := range reports {
		d := mapping(item)
		dir, runID, key := text(d["workDir"]), text(d["runId"]), text(d["subjectKey"])
		if dir == "" || len(dir) > 4096 || !modern && runID == "" || len(runID) > 64 || modern && (key == "" || len(key) > 256) {
			return invalid("Invalid workspace directory.")
		}
		if _, present := d["runId"]; present && runID == "" {
			return invalid("Invalid workspace run ID.")
		}
		if !modern {
			delete(d, "subjectKey")
		}
		if modern && uniquePaths[dir] {
			return invalid("Directory paths must be unique within a report.")
		}
		uniquePaths[dir] = true
		if raw, present := d["cleanup"]; present && modern {
			cleanup := mapping(raw)
			receipt := text(cleanup["reportId"])
			_, validDiscard := cleanup["discardsUntracked"].(bool)
			if receipt == "" || len(receipt) > 64 || !validDiscard || !slices.Contains([]string{"allowed", "inUse", "changed", "trackedChanges", "unpushed", "missingEvidence", "gitFailed"}, text(cleanup["reason"])) {
				return invalid("Invalid workspace cleanup receipt.")
			}
			d["cleanup"] = object{"reportId": receipt, "reason": cleanup["reason"], "discardsUntracked": cleanup["discardsUntracked"]}
		} else {
			delete(d, "cleanup")
		}
		if last, ok := d["lastUsedAt"].(string); !ok || len(last) > 64 {
			return invalid("Invalid workspace date.")
		}
		if _, ok := d["unpushed"].(bool); !ok {
			return invalid("Invalid workspace state.")
		}
		if v, exists := d["sizeBytes"]; exists {
			if n, ok := integer(v); !ok || n < 0 {
				return invalid("Invalid workspace size.")
			}
		}
	}
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the runner before reading the previous report so disk samples and cleanup receipts are consistent.
	var previousRaw sql.NullString
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "workspace_usage"="workspace_usage" WHERE "id"=?`, runnerID); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT "workspace_usage" FROM "ag_runners" WHERE "id"=? AND "status"<>'revoked'`, runnerID).Scan(&previousRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return revoked()
	}
	if err != nil {
		return err
	}
	previous := mapping(decoded(previousRaw))
	byDir := map[string]object{}
	for _, item := range array(previous["workspaces"]) {
		row := mapping(item)
		byDir[text(row["workDir"])] = row
	}
	remove, keep := []string{}, []string{}
	decisions, workspaces := []object{}, []object{}
	unpushed := 0
	resolved, err := resolveWorkspaces(ctx, tx, s.h.Subjects, reports)
	if err != nil {
		return err
	}
	dirs := map[string]bool{}
	for i, item := range reports {
		row := mapping(item)
		workDir, runID := text(row["workDir"]), text(row["runId"])
		dirs[workDir] = true
		resolution := resolved[i]
		var kind, subject any
		if resolution.subject.kind != "" {
			kind, subject = resolution.subject.kind, resolution.subject.id
		}
		settled, reason := resolution.settled, resolution.reason
		if runID != "" {
			switch settled {
			case true:
				remove = append(remove, runID)
			case false:
				keep = append(keep, runID)
			}
		}
		workspace := object{"workDir": workDir, "lastUsedAt": row["lastUsedAt"], "unpushed": row["unpushed"], "subjectKind": kind, "subjectId": subject, "settled": settled}
		if row["unpushed"] == true {
			unpushed++
		}
		for _, key := range []string{"runId", "subjectKey", "sizeBytes"} {
			if v, ok := row[key]; ok {
				workspace[key] = v
			}
		}
		if reportID != "" {
			decision := object{"reportId": reportID, "workDir": workDir, "lastUsedAt": row["lastUsedAt"], "settled": settled, "reason": reason, "commits": []any{}}
			if runID != "" {
				decision["runId"] = runID
			}
			workspace["decision"] = decision
			decisions = append(decisions, decision)
		}
		old, receipt := byDir[workDir], mapping(row["cleanup"])
		oldDecision := mapping(old["decision"])
		if settled == true && receipt != nil && text(receipt["reportId"]) != "" && receipt["reportId"] == oldDecision["reportId"] && len(array(oldDecision["commits"])) == 0 && old["subjectKind"] == kind && old["subjectId"] == subject && old["runId"] == row["runId"] && old["lastUsedAt"] == row["lastUsedAt"] && old["settled"] == true {
			workspace["cleanup"] = receipt
		}
		workspaces = append(workspaces, workspace)
	}
	sort.SliceStable(workspaces, func(i, j int) bool { return text(workspaces[i]["lastUsedAt"]) > text(workspaces[j]["lastUsedAt"]) })
	usage := object{"intervalMs": 3600000, "disk": normalizeDisk(body["disk"]), "count": len(workspaces), "unpushedCount": unpushed, "measuredAt": nowText(), "workspaces": workspaces}
	if diskAt := previous["diskMeasuredAt"]; diskAt != nil {
		usage["disk"], usage["diskMeasuredAt"] = previous["disk"], diskAt
	}
	if at := text(previous["measuredAt"]); at != "" && len(reports) > 0 && len(reports) < 1000 {
		if err = forgetSessions(ctx, tx, runnerID, at, dirs, database.IsOracle(s.h.DB)); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE "ag_runners" SET "workspace_usage"=? WHERE "id"=?`, jsonValue(usage), runnerID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.changed(ctx, runnerID)
	out["remove"], out["keep"] = remove, keep
	if reportID != "" {
		out["decisions"] = decisions
	}
	return data(w, out)
}

func forgetSessions(ctx context.Context, tx *sql.Tx, runnerID, at string, kept map[string]bool, oracle bool) error {
	pagination := ` LIMIT 1000`
	if oracle {
		pagination = ` FETCH FIRST 1000 ROWS ONLY`
	}
	rows, err := tx.QueryContext(ctx, `SELECT s."id",s."work_dir" FROM "ag_sessions" s WHERE s."runner_id"=? AND s."poisoned"=? AND NULLIF(s."work_dir", '') IS NOT NULL AND s."updated_at"<=? AND NOT EXISTS(SELECT 1 FROM "ag_runs" r WHERE r."runner_id"=s."runner_id" AND r."work_dir"=s."work_dir" AND r."status" IN ('dispatched','running'))`+pagination, runnerID, false, database.UTCDateTime(at))
	if err != nil {
		return err
	}
	var removed []string
	for rows.Next() {
		var id, dir string
		if err = rows.Scan(&id, &dir); err != nil {
			rows.Close()
			return err
		}
		if !kept[dir] {
			removed = append(removed, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range removed {
		if _, err = tx.ExecContext(ctx, `UPDATE "ag_sessions" SET "poisoned"=? WHERE "id"=?`, true, id); err != nil {
			return err
		}
	}
	return nil
}

func workspaceCategory(row object) string {
	if row["settled"] == false {
		return "active"
	}
	cleanup := mapping(row["cleanup"])
	if row["settled"] == true && row["unpushed"] != true && (cleanup == nil || cleanup["reason"] == "allowed") {
		return "ended"
	}
	return "retained"
}

func workspaceTotals(v any) (object, []any) {
	if v == nil {
		return nil, []any{}
	}
	usage := mapping(v)
	totals := object{}
	for k, value := range usage {
		if k != "workspaces" {
			totals[k] = value
		}
	}
	rows := array(usage["workspaces"])
	counts := map[string]int{"all": len(rows), "active": 0, "ended": 0, "retained": 0}
	bytes, unknown := 0, 0
	for _, row := range rows {
		d := mapping(row)
		counts[workspaceCategory(d)]++
		if size, ok := integer(d["sizeBytes"]); ok {
			bytes += size
		} else {
			unknown++
		}
	}
	totals["counts"], totals["totalBytes"], totals["sizeUnknownCount"] = counts, bytes, unknown
	return totals, rows
}

func (s *service) workspaces(w http.ResponseWriter, r *http.Request, v runner, a access) error {
	page, size, err := pageOf(r)
	if err != nil {
		return err
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "all"
	}
	if !slices.Contains([]string{"all", "active", "retained", "ended"}, status) {
		return invalid("Unknown workspace status.")
	}
	totals, rows := workspaceTotals(v.public["workspaceUsage"])
	visible := []any{}
	if a.machine(v) {
		for _, row := range rows {
			if status == "all" || workspaceCategory(mapping(row)) == status {
				visible = append(visible, row)
			}
		}
	}
	total := len(visible)
	first := min(total, (page-1)*size)
	last := min(total, first+size)
	return send(w, http.StatusOK, object{"data": visible[first:last], "meta": object{"total": total, "page": page, "pageSize": size, "usage": totals}})
}
