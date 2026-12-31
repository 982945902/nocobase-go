package approvals

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/migration"
)

func nodeName(model workflow, key, locale string) string {
	if step := model.Places[key]; step != nil && step.Name != "" {
		return model.text(step.Name, locale)
	}
	return key
}

func visibleValues(values object, access map[string]string) object {
	out := make(object, len(access))
	for field := range access {
		out[field] = values[field]
	}
	return out
}

func taskIsHandled(t task) bool {
	return slices.Contains([]string{"approved", "rejected", "returned", "done", "transferred"}, t.Status)
}

func (s *service) taskView(ctx context.Context, db migration.Conn, v viewer, model workflow, t task, allow bool) (object, error) {
	var who object
	var err error
	if t.Assignee.Valid {
		who, err = person(ctx, db, t.Assignee.String)
		if err != nil {
			return nil, err
		}
	}
	data := object{"id": id(t.ID), "kind": t.Kind, "status": t.Status, "nodeKey": t.Node, "nodeName": nodeName(model, t.Node, v.locale), "assignee": who, "comment": nullString(t.Comment), "actedAt": timestamp(t.Acted), "createdAt": timestamp(t.Created), "workStartedAt": timestamp(t.WorkStarted)}
	if t.Auto.Valid {
		data["auto"] = t.Auto.String
	}
	if allow && v.personal && t.Assignee.String == v.id && t.Status == "pending" {
		step := model.Places[t.Node]
		allowed, needs := nodeActions(step)
		if step != nil && len(allowed) > 0 {
			targets, err := returnTargets(ctx, db, t.RunID, step, model, v.locale)
			if err != nil {
				return nil, err
			}
			if len(targets) == 0 {
				allowed = slices.DeleteFunc(allowed, func(item string) bool { return item == "return" })
			}
			data["allowed"], data["needsComment"], data["returnTargets"] = allowed, needs, targets
		}
	}
	return data, nil
}

func (s *service) respondDocument(w http.ResponseWriter, r *http.Request, v viewer, documentID int64, code int) error {
	view, err := s.documentView(r.Context(), s.db(), v, documentID)
	if err != nil {
		return err
	}
	return respond(w, code, view)
}

func (s *service) documentView(ctx context.Context, db migration.Conn, v viewer, documentID int64) (object, error) {
	doc, err := findDocument(ctx, db, documentID)
	if err != nil {
		return nil, err
	}
	allowed, err := s.canReadDocument(ctx, db, v, doc)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, notParticipant()
	}
	def, err := documentVersion(ctx, db, doc)
	if err != nil {
		return nil, err
	}
	model, err := def.model()
	if err != nil {
		return nil, err
	}
	card := model.card(doc.Key, v.locale)
	who, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return nil, err
	}
	applicant := v.personal && doc.Applicant == v.id
	admin := v.can(ctx, documentsResource, "view")
	manager := v.can(ctx, documentsResource, "manage")
	read := []string{}
	write, page := "", ""
	if applicant {
		read = append(read, applicantColumns(model, doc.Status)...)
		if doc.Status == "draft" {
			write, page = "start", "start"
		}
		if doc.Status == "returned" {
			write, page = "resubmit", "start"
		}
	}
	if admin {
		read = append(read, "start", "resubmit")
		for key := range model.Places {
			read = append(read, key)
		}
	}
	var r run
	var all []task
	var historical []task
	if doc.Run.Valid {
		r, err = findRun(ctx, db, doc.Run.Int64)
		if err != nil {
			return nil, err
		}
		all, err = tasks(ctx, db, `WHERE run_id=? ORDER BY id`, r.ID)
		if err != nil {
			return nil, err
		}
		historical, err = tasks(ctx, db, `WHERE assignee_id=? AND run_id IN (SELECT id FROM approval_flow_runs WHERE document_id=?) ORDER BY id`, v.id, doc.ID)
		if err != nil {
			return nil, err
		}
	}
	my := []object{}
	copies := []object{}
	for _, t := range historical {
		if t.Kind == "cc" || taskIsHandled(t) || t.Status == "pending" {
			read = append(read, t.Node)
		}
		if t.Kind == "cc" {
			copyRun, err := findRun(ctx, db, t.RunID)
			if err != nil {
				return nil, err
			}
			copies = append(copies, object{"taskId": id(t.ID), "runSeq": copyRun.Seq, "nodeName": nodeName(model, t.Node, v.locale), "createdAt": timestamp(t.Created), "status": t.Status})
		}
		if page == "" && taskIsHandled(t) {
			page = t.Node
		}
	}
	for _, t := range all {
		if v.personal && t.Assignee.String == v.id && t.Status == "pending" {
			if write == "" {
				write, page = t.Node, t.Node
			}
			view, err := s.taskView(ctx, db, v, model, t, true)
			if err != nil {
				return nil, err
			}
			my = append(my, view)
		}
	}
	access := model.access(read, write)
	values := visibleValues(doc.Values, access)
	summary, _ := documentSummary(model, doc.Values, access, v.locale)
	withdraw := object{"allowed": false}
	if applicant && doc.Status == "running" && r.ID != 0 {
		rule, err := withdrawBlocker(ctx, db, r, model)
		if err != nil {
			return nil, err
		}
		withdraw["allowed"] = rule == ""
		if rule != "" {
			withdraw["reason"] = rule
		}
	}
	canComment := r.ID != 0 && v.personal && (applicant || slices.ContainsFunc(historical, func(t task) bool {
		return t.Status != "waiting" && t.Status != "unassigned"
	}))
	actions := object{"submit": applicant && doc.Status == "draft", "resubmit": applicant && doc.Status == "returned", "edit": applicant && (doc.Status == "draft" || doc.Status == "returned"), "delete": applicant && doc.Status == "draft", "cancel": applicant && doc.Status == "returned", "terminate": manager && (doc.Status == "running" || doc.Status == "returned"), "manage": manager && doc.Status == "running", "comment": canComment, "withdraw": withdraw}
	var runView any
	var original any
	if r.ID != 0 {
		actions["extensions"] = []object{}
		nodes, err := s.runNodes(ctx, db, model, v, r, all)
		if err != nil {
			return nil, err
		}
		runView = object{"id": id(r.ID), "seq": r.Seq, "revision": r.Revision, "status": r.Status, "currentNodeKey": nullString(r.Current), "startedAt": timestamp(r.Started), "endedAt": timestamp(r.Ended), "nodes": nodes}
		original = visibleValues(r.Initial, access)
	}
	var versionInfo any
	if doc.Version.Valid || r.ID != 0 {
		versionInfo = object{"id": id(def.ID), "no": def.No}
	}
	name, title := asString(card["name"]), nameForDocument(model, doc, who, values, v.locale)
	data := object{"id": id(doc.ID), "refKey": model.visibleReference(doc), "approvalKey": doc.Key, "name": name, "icon": card["icon"], "status": doc.Status, "title": title, "summary": summary, "initiator": who, "version": versionInfo, "run": runView, "values": values, "initialValues": original, "fields": model.fieldViews(access, v.locale), "myTasks": my, "myCopies": copies, "actions": actions}
	if len(doc.WriteBackResults) > 0 {
		visible := []object{}
		for _, result := range doc.WriteBackResults {
			field, _, _ := strings.Cut(strings.TrimPrefix(asString(result["path"]), "values."), ".")
			if _, allowed := access[field]; allowed {
				visible = append(visible, result)
			}
		}
		data["writeBackResults"] = visible
	}
	if doc.Status == "returned" {
		data["revisionCause"] = "return"
		if r.Cause.Valid {
			data["revisionCause"] = r.Cause.String
		}
	}
	if doc.Status == "draft" && doc.Plugin.Valid {
		data["pluginDraft"] = true
	}
	s.attachPage(ctx, data, def, model, page, "document/"+id(doc.ID), v.locale)
	return data, nil
}

func applicantColumns(model workflow, status string) []string {
	switch status {
	case "returned":
		return []string{"resubmit"}
	case "draft":
		return []string{"start"}
	}
	columns := []string{"start"}
	for key, step := range model.Places {
		if step.Type == "cc" {
			columns = append(columns, key)
		}
	}
	return columns
}
func documentSummary(m workflow, values object, access map[string]string, locale string) (object, object) {
	data, titles := object{}, object{}
	for _, field := range stringsOf(m.Approval["summary"]) {
		if access[field] == "" {
			continue
		}
		data[field] = values[field]
		titles[field] = field
		for _, model := range m.Fields {
			if model["name"] == field && asString(model["title"]) != "" {
				titles[field] = m.text(asString(model["title"]), locale)
				break
			}
		}
	}
	return data, titles
}

func (s *service) runNodes(ctx context.Context, db migration.Conn, model workflow, v viewer, r run, all []task) ([]object, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,node_key,node_type,status,outcome FROM approval_flow_node_runs WHERE run_id=? ORDER BY id`, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		id                int64
		key, kind, status string
		outcome           sql.NullString
	}
	history := []row{}
	for rows.Next() {
		var entry row
		if err := rows.Scan(&entry.id, &entry.key, &entry.kind, &entry.status, &entry.outcome); err != nil {
			return nil, err
		}
		history = append(history, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	data := []object{}
	seen := make(map[string]bool)
	for _, entry := range history {
		seen[entry.key] = true
		status := entry.status
		if status == "completed" {
			status = "done"
		}
		if status == "cancelled" {
			status = "stopped"
		}
		step := model.Places[entry.key]
		work := step != nil && (step.Type == "approve" || step.Type == "handle")
		var seats []task
		views := []object{}
		for _, t := range all {
			if t.NodeRunID != entry.id {
				continue
			}
			view, err := s.taskView(ctx, db, v, model, t, r.Status == "running")
			if err != nil {
				return nil, err
			}
			views = append(views, view)
			if work {
				seats = append(seats, t)
			}
		}
		item := object{"key": entry.key, "type": entry.kind, "name": nodeName(model, entry.key, v.locale), "status": status, "tasks": views}
		if work {
			item["policy"] = nodePolicy(step)
			item["verdict"] = nodeVerdict(step, seats, 0, "")
		}
		if step != nil && step.Description != "" {
			item["description"] = model.text(step.Description, v.locale)
		}
		data = append(data, item)
	}
	if r.Status == "running" {
		for _, step := range model.Nodes {
			if !seen[step.Key] && step.Type != "branch" {
				data = append(data, object{"key": step.Key, "name": nodeName(model, step.Key, v.locale), "type": step.Type, "status": "todo", "tasks": []object{}})
			}
		}
	}
	return data, nil
}

func (s *service) summaryView(ctx context.Context, db migration.Conn, v viewer, doc document, manage bool, taskNode string) (object, error) {
	def, err := documentVersion(ctx, db, doc)
	if err != nil {
		return nil, err
	}
	model, err := def.model()
	if err != nil {
		return nil, err
	}
	who, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return nil, err
	}
	read := []string{}
	if doc.Applicant == v.id && v.personal {
		read = append(read, applicantColumns(model, doc.Status)...)
	}
	if taskNode != "" {
		read = append(read, taskNode)
	}
	if manage {
		read = append(read, "start", "resubmit")
		for key := range model.Places {
			read = append(read, key)
		}
	}
	if !manage && taskNode == "" && doc.Applicant != v.id && v.personal {
		columns, err := stringRows(ctx, db, `SELECT DISTINCT t.node_key FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.assignee_id=? AND t.status NOT IN ('waiting','unassigned')`, doc.ID, v.id)
		if err != nil {
			return nil, err
		}
		read = append(read, columns...)
	}
	access := model.access(read, "")
	summary, titles := documentSummary(model, doc.Values, access, v.locale)
	card := model.card(doc.Key, v.locale)
	data := object{"id": id(doc.ID), "refKey": model.visibleReference(doc), "approvalKey": doc.Key, "name": card["name"], "icon": card["icon"], "title": nameForDocument(model, doc, who, visibleValues(doc.Values, access), v.locale), "summary": summary, "summaryTitles": titles, "status": doc.Status, "initiator": who, "versionNo": nil, "currentNodeKey": nil, "currentNodeName": nil, "startedAt": nil, "endedAt": nil}
	if doc.Plugin.Valid && doc.Status == "draft" {
		data["pluginDraft"] = true
	}
	if doc.Version.Valid {
		data["versionNo"] = def.No
	}
	if doc.Run.Valid {
		r, err := findRun(ctx, db, doc.Run.Int64)
		if err != nil {
			return nil, err
		}
		data["startedAt"], data["endedAt"], data["currentNodeKey"] = timestamp(r.Started), timestamp(r.Ended), nullString(r.Current)
		if r.Current.Valid {
			data["currentNodeName"] = nodeName(model, r.Current.String, v.locale)
		}
		if doc.Status == "returned" {
			data["revisionCause"] = "return"
			if r.Cause.Valid {
				data["revisionCause"] = r.Cause.String
			}
		}
		if manage {
			data["lastActionAt"] = timestamp(doc.Updated)
			data["waitingSince"] = nil
			if doc.Status == "running" || doc.Status == "returned" {
				data["waitingSince"] = timestamp(doc.Changed)
			}
			all, err := tasks(ctx, db, `WHERE run_id=? AND status IN ('pending','unassigned') ORDER BY id`, r.ID)
			if err != nil {
				return nil, err
			}
			assignees := []object{}
			seen := make(map[string]bool)
			unassigned := false
			for _, t := range all {
				uid := t.Assignee.String
				if uid == "" {
					unassigned = true
					continue
				}
				if seen[uid] {
					continue
				}
				seen[uid] = true
				who, err := person(ctx, db, uid)
				if err != nil {
					return nil, err
				}
				if who != nil {
					assignees = append(assignees, who)
				}
			}
			data["assignees"], data["unassigned"] = assignees, unassigned
		}
	}
	return data, nil
}

func (s *service) listDocuments(w http.ResponseWriter, r *http.Request, v viewer) error {
	ctx, db, q := r.Context(), s.db(), r.URL.Query()
	mine, ref := q.Get("mine") == "true", q.Get("refKey")
	manage := v.can(ctx, documentsResource, "view")
	if mine && !v.personal || !mine && ref == "" && !manage {
		return denied()
	}
	filters, args := []string{"1=1"}, []any{}
	if mine {
		filters = append(filters, "d.applicant_id=?")
		args = append(args, v.id)
	} else if !manage {
		if !v.personal {
			return denied()
		}
		filters = append(filters, `(d.applicant_id=? OR EXISTS (SELECT 1 FROM approval_flow_runs rr JOIN approval_flow_tasks tt ON tt.run_id=rr.id WHERE rr.document_id=d.id AND tt.assignee_id=? AND tt.status NOT IN ('waiting','unassigned'))) `)
		args = append(args, v.id, v.id)
	} else if ref == "" {
		filters = append(filters, `d.status<>'draft'`)
	}
	if ref != "" {
		filters = append(filters, "d.ref_key=?")
		args = append(args, ref)
	}
	if key := q.Get("approvalKey"); key != "" {
		if !keyPattern.MatchString(key) {
			return invalid("INVALID_ARGUMENT", "Invalid approval key.")
		}
		filters = append(filters, "d.approval_key=?")
		args = append(args, key)
	}
	if version := q.Get("versionNo"); version != "" {
		if !validID(version) {
			return invalid("INVALID_ARGUMENT", "Invalid version number.")
		}
		filters = append(filters, "v.no=?")
		args = append(args, version)
	}
	from := ` FROM approval_flow_documents d LEFT JOIN approval_flow_versions v ON v.id=d.version_id LEFT JOIN approval_flow_runs z ON z.id=d.run_id WHERE `
	term := strings.TrimSpace(q.Get("q"))
	if term != "" || ref != "" {
		return s.searchDocuments(w, r, v, from+strings.Join(filters, " AND "), args, mine, manage, term, ref)
	}
	summaryCounts := object{}
	if manage && !mine && ref == "" {
		var running, returned, finished, all int
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN d.status IN ('running','returned') THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN d.status='returned' THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN d.status IN ('approved','rejected','withdrawn','terminated') THEN 1 ELSE 0 END),0),count(*)`+from+strings.Join(filters, " AND "), args...).Scan(&running, &returned, &finished, &all); err != nil {
			return err
		}
		summaryCounts = object{"running": running, "returned": returned, "finished": finished, "all": all}
	}
	if status := q.Get("status"); status != "" {
		if mine && status == "returned" && q.Get("includePluginDrafts") == "true" {
			filters = append(filters, `(d.status='returned' OR (d.status='draft' AND d.plugin_source IS NOT NULL))`)
		} else {
			states := strings.Split(status, ",")
			parts := make([]string, len(states))
			for i, item := range states {
				parts[i] = "?"
				args = append(args, item)
			}
			filters = append(filters, "d.status IN ("+strings.Join(parts, ",")+")")
			if mine && status == "draft" && q.Get("includePluginDrafts") == "false" {
				filters = append(filters, "d.plugin_source IS NULL")
			}
		}
	}
	where := from + strings.Join(filters, " AND ")
	var total int
	if err := db.QueryRowContext(ctx, `SELECT count(*)`+where, args...).Scan(&total); err != nil {
		return err
	}
	order := `d.id DESC`
	if !mine {
		switch q.Get("sort") {
		case "waiting":
			order = `d.status_changed_at ASC,d.id ASC`
		case "ended":
			order = `z.ended_at DESC NULLS LAST,d.id DESC`
		case "submitted", "":
			order = `z.started_at DESC NULLS LAST,d.id DESC`
		default:
			return invalid("INVALID_ARGUMENT", "Invalid document sort.")
		}
	}
	page, size := queryInt(r, "page", 1, 1000000), queryInt(r, "pageSize", 20, 100)
	ids, err := stringRows(ctx, db, `SELECT CAST(d.id AS text)`+where+" ORDER BY "+order+" LIMIT ? OFFSET ?", append(args, size, (page-1)*size)...)
	if err != nil {
		return err
	}
	data := []object{}
	for _, key := range ids {
		doc, err := findDocument(ctx, db, key)
		if err != nil {
			return err
		}
		view, err := s.summaryView(ctx, db, v, doc, manage && !mine, "")
		if err != nil {
			return err
		}
		data = append(data, view)
	}
	meta := object{"total": total, "page": page, "pageSize": size}
	if len(summaryCounts) > 0 {
		meta["counts"] = summaryCounts
	}
	return respondList(w, data, meta)
}

func (s *service) searchDocuments(w http.ResponseWriter, r *http.Request, v viewer, where string, args []any, mine, manage bool, term, ref string) error {
	ctx, db, query := r.Context(), s.db(), r.URL.Query()
	order := `d.id DESC`
	if !mine {
		switch query.Get("sort") {
		case "waiting":
			order = `d.status_changed_at ASC,d.id ASC`
		case "ended":
			order = `z.ended_at DESC NULLS LAST,d.id DESC`
		case "submitted", "":
			order = `z.started_at DESC NULLS LAST,d.id DESC`
		default:
			return invalid("INVALID_ARGUMENT", "Invalid document sort.")
		}
	}
	keys, err := stringRows(ctx, db, `SELECT CAST(d.id AS text)`+where+` ORDER BY `+order, args...)
	if err != nil {
		return err
	}
	page, size := queryInt(r, "page", 1, 1000000), queryInt(r, "pageSize", 20, 100)
	statuses := strings.Split(query.Get("status"), ",")
	total, running, returned, finished, all := 0, 0, 0, 0, 0
	data := []object{}
	for _, key := range keys {
		doc, err := findDocument(ctx, db, key)
		if err != nil {
			return err
		}
		view, err := s.summaryView(ctx, db, v, doc, manage && !mine, "")
		if err != nil {
			return err
		}
		if ref != "" && view["refKey"] != ref || !matchesSearch(view, term, manage && !mine) {
			continue
		}
		all++
		switch doc.Status {
		case "returned":
			returned++
			running++
		case "running":
			running++
		case "approved", "rejected", "withdrawn", "terminated":
			finished++
		}
		if query.Get("status") != "" {
			matched := slices.Contains(statuses, doc.Status)
			if mine && doc.Status == "draft" && doc.Plugin.Valid {
				if query.Get("status") == "returned" && query.Get("includePluginDrafts") == "true" {
					matched = true
				}
				if query.Get("status") == "draft" && query.Get("includePluginDrafts") == "false" {
					matched = false
				}
			}
			if !matched {
				continue
			}
		}
		if total >= (page-1)*size && len(data) < size {
			data = append(data, view)
		}
		total++
	}
	meta := object{"total": total, "page": page, "pageSize": size}
	if manage && !mine && ref == "" {
		meta["counts"] = object{"running": running, "returned": returned, "finished": finished, "all": all}
	}
	return respondList(w, data, meta)
}

func matchesSearch(view object, term string, byApplicant bool) bool {
	if term == "" || view["id"] == strings.TrimPrefix(term, "#") {
		return true
	}
	needle := strings.ToLower(term)
	return strings.Contains(strings.ToLower(asString(view["title"])), needle) || byApplicant && strings.Contains(strings.ToLower(asString(asObject(view["initiator"])["nickname"])), needle)
}
func (s *service) listTasks(w http.ResponseWriter, r *http.Request, v viewer) error {
	ctx, db, q := r.Context(), s.db(), r.URL.Query()
	box := q.Get("box")
	if box == "" {
		box = "pending"
	}
	where := `t.assignee_id=?`
	args := []any{v.id}
	switch box {
	case "pending":
		where += ` AND t.status='pending' AND z.latest=true AND z.status='running'`
	case "done":
		where += ` AND t.status IN ('approved','rejected','returned','done','transferred') AND t.auto IS NULL`
		if result := q.Get("result"); result != "" {
			if !slices.Contains([]string{"approved", "rejected", "returned"}, result) {
				return invalid("INVALID_ARGUMENT", "Invalid task result.")
			}
			where += ` AND t.status=?`
			args = append(args, result)
		}
	case "cc":
		where += ` AND t.kind='cc'`
		if read := q.Get("read"); read == "true" {
			where += ` AND t.status='read'`
		} else if read == "false" {
			where += ` AND t.status='unread'`
		}
	default:
		return invalid("INVALID_ARGUMENT", "Unknown approval task box.")
	}
	if key := q.Get("approvalKey"); key != "" {
		where += ` AND t.approval_key=?`
		args = append(args, key)
	}
	term := strings.TrimSpace(q.Get("q"))
	from := ` FROM approval_flow_tasks t JOIN approval_flow_runs z ON z.id=t.run_id JOIN approval_flow_documents d ON d.id=z.document_id WHERE `
	meta, data := object{}, []object{}
	size := queryInt(r, "pageSize", 20, 100)
	page := 0
	offset := 0
	order := "t.id DESC"
	if q.Get("page") != "" {
		page = queryInt(r, "page", 1, 1000000)
		offset = (page - 1) * size
		var total int
		if term == "" {
			if err := db.QueryRowContext(ctx, `SELECT count(*)`+from+where, args...).Scan(&total); err != nil {
				return err
			}
		}
		meta = object{"total": total, "page": page, "pageSize": size}
	} else if token := q.Get("pageToken"); token != "" {
		cursor, err := decodeCursor(token)
		if err != nil {
			return err
		}
		where += ` AND t.id<?`
		args = append(args, cursor)
	}
	statement := `SELECT CAST(t.id AS text)` + from + where + ` ORDER BY ` + order
	if term == "" {
		statement += ` LIMIT ? OFFSET ?`
		args = append(args, size+1, offset)
	}
	ids, err := stringRows(ctx, db, statement, args...)
	if err != nil {
		return err
	}
	if term == "" && len(ids) > size {
		ids = ids[:size]
		if page == 0 {
			meta["nextPageToken"] = encodeCursor(ids[size-1])
		}
	}
	matches := 0
	for _, key := range ids {
		t, err := scanTask(db.QueryRowContext(ctx, taskSelect+`WHERE id=?`, key))
		if err != nil {
			return err
		}
		run, err := findRun(ctx, db, t.RunID)
		if err != nil {
			return err
		}
		doc, err := findDocument(ctx, db, run.DocumentID)
		if err != nil {
			return err
		}
		def, err := findVersion(ctx, db, "id=?", run.VersionID)
		if err != nil {
			return err
		}
		model, err := def.model()
		if err != nil {
			return err
		}
		view, err := s.taskView(ctx, db, v, model, t, false)
		if err != nil {
			return err
		}
		summary, err := s.summaryView(ctx, db, v, doc, false, t.Node)
		if err != nil {
			return err
		}
		if term != "" {
			if !matchesSearch(summary, term, false) {
				continue
			}
			matches++
			if matches <= offset || len(data) >= size {
				if page == 0 && len(data) == size {
					meta["nextPageToken"] = encodeCursor(asString(asObject(data[len(data)-1]["task"])["id"]))
					break
				}
				continue
			}
		}
		item := object{"task": view, "document": summary}
		s.attachPage(ctx, item, def, model, t.Node, "document/"+id(doc.ID), v.locale)
		if t.Kind == "cc" {
			item["copy"] = object{"taskId": key, "runSeq": run.Seq, "nodeName": view["nodeName"], "createdAt": view["createdAt"], "status": t.Status}
		}
		data = append(data, item)
	}
	if term != "" && page != 0 {
		meta["total"] = matches
	}
	return respondList(w, data, meta)
}

func taskBadgeCounts(ctx context.Context, db migration.Conn, id string) (object, error) {
	var pending, revise, cc int
	err := db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM approval_flow_tasks WHERE assignee_id=? AND status='pending'),
 (SELECT count(*) FROM approval_flow_documents d LEFT JOIN approval_flows f ON f.key=d.approval_key
  LEFT JOIN approval_flow_versions v ON v.id=f.current_version_id
  WHERE d.applicant_id=? AND (d.status='returned' OR (d.status='draft' AND d.plugin_source IS NOT NULL AND v.state='ready'))),
 (SELECT count(*) FROM approval_flow_tasks WHERE assignee_id=? AND kind='cc' AND status='unread')`, id, id, id).Scan(&pending, &revise, &cc)
	if err != nil {
		return nil, err
	}
	return object{"pending": pending, "toRevise": revise, "ccUnread": cc}, nil
}

func (s *service) taskCounts(w http.ResponseWriter, r *http.Request, v viewer) error {
	counts, err := taskBadgeCounts(r.Context(), s.db(), v.id)
	if err != nil {
		return err
	}
	return respond(w, 200, counts)
}

type groupTotals struct {
	Key      string            `json:"approvalKey"`
	Pending  int               `json:"pending"`
	Done     bool              `json:"done"`
	Copied   bool              `json:"copied"`
	Unread   int               `json:"unread"`
	Started  bool              `json:"started"`
	Running  int               `json:"running"`
	Returned int               `json:"returned"`
	Drafts   int               `json:"drafts"`
	Assigned int               `json:"assigned"`
	Name     string            `json:"name,omitempty"`
	Icon     string            `json:"icon,omitempty"`
	Names    map[string]string `json:"names,omitempty"`
}

func taskGroupTotals(ctx context.Context, db migration.Conn, id string) ([]groupTotals, error) {
	rows, err := db.QueryContext(ctx, `WITH tasks AS (
 SELECT approval_key,
 SUM(CASE WHEN status='pending' THEN 1 ELSE 0 END) AS pending,
 MAX(CASE WHEN kind<>'cc' AND status IN ('approved','rejected','returned','done','transferred') THEN 1 ELSE 0 END) AS acted,
 MAX(CASE WHEN kind='cc' THEN 1 ELSE 0 END) AS copied,
 SUM(CASE WHEN kind='cc' AND status='unread' THEN 1 ELSE 0 END) AS unread
 FROM approval_flow_tasks WHERE assignee_id=? GROUP BY approval_key
), docs AS (
 SELECT approval_key,
 SUM(CASE WHEN status='running' THEN 1 ELSE 0 END) AS running,
 SUM(CASE WHEN status='returned' THEN 1 ELSE 0 END) AS returned,
 SUM(CASE WHEN status='draft' AND plugin_source IS NULL THEN 1 ELSE 0 END) AS drafts,
 SUM(CASE WHEN status='draft' AND plugin_source IS NOT NULL THEN 1 ELSE 0 END) AS assigned
 FROM approval_flow_documents WHERE applicant_id=? GROUP BY approval_key
), keys AS (
 SELECT approval_key FROM tasks WHERE pending>0 OR acted=1 OR copied=1 UNION SELECT approval_key FROM docs
)
SELECT k.approval_key,COALESCE(t.pending,0),COALESCE(t.acted,0),COALESCE(t.copied,0),COALESCE(t.unread,0),
 d.approval_key IS NOT NULL,COALESCE(d.running,0),COALESCE(d.returned,0),COALESCE(d.drafts,0),COALESCE(d.assigned,0),v.files
 FROM keys k LEFT JOIN tasks t ON t.approval_key=k.approval_key LEFT JOIN docs d ON d.approval_key=k.approval_key
 LEFT JOIN approval_flows f ON f.key=k.approval_key LEFT JOIN approval_flow_versions v ON v.id=f.current_version_id AND v.state='ready'
 ORDER BY k.approval_key`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := []groupTotals{}
	for rows.Next() {
		var g groupTotals
		var files []byte
		if err := rows.Scan(&g.Key, &g.Pending, &g.Done, &g.Copied, &g.Unread, &g.Started, &g.Running, &g.Returned, &g.Drafts, &g.Assigned, &files); err != nil {
			return nil, err
		}
		if files != nil {
			var bundle map[string]string
			if err := json.Unmarshal(files, &bundle); err != nil {
				return nil, err
			}
			var info struct{ Name, Icon string }
			if err := json.Unmarshal([]byte(bundle["approval.json"]), &info); err != nil {
				return nil, err
			}
			g.Name, g.Icon = info.Name, info.Icon
			for file, raw := range bundle {
				if !strings.HasPrefix(file, "locales/") || !strings.HasSuffix(file, ".json") {
					continue
				}
				var texts map[string]any
				if json.Unmarshal([]byte(raw), &texts) != nil {
					continue
				}
				if name, ok := texts[g.Name].(string); ok {
					if g.Names == nil {
						g.Names = map[string]string{}
					}
					g.Names[strings.TrimSuffix(strings.TrimPrefix(file, "locales/"), ".json")] = name
				}
			}
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

func (s *service) taskGroups(w http.ResponseWriter, r *http.Request, v viewer) error {
	rows, err := taskGroupTotals(r.Context(), s.db(), v.id)
	if err != nil {
		return err
	}
	groups := map[string][]object{"pending": {}, "done": {}, "cc": {}, "mine": {}}
	for _, row := range rows {
		name, icon := row.Name, row.Icon
		if name == "" {
			name = row.Key
			row.Drafts, row.Assigned = 0, 0
		} else if title, ok := row.Names[v.locale]; ok {
			name = title
		} else if title, ok := row.Names["en-US"]; ok {
			name = title
		}
		if icon == "" {
			icon = "file-check"
		}
		add := func(box string, count int) object {
			item := object{"approvalKey": row.Key, "name": name, "icon": icon, "count": count}
			groups[box] = append(groups[box], item)
			return item
		}
		if row.Pending > 0 {
			add("pending", row.Pending)
		}
		if row.Done {
			add("done", 0)
		}
		if row.Copied {
			add("cc", row.Unread)
		}
		if row.Started {
			waiting := row.Returned + row.Assigned
			item := add("mine", row.Running+waiting)
			item["alert"], item["drafts"] = waiting, row.Drafts
		}
	}
	for _, items := range groups {
		slices.SortStableFunc(items, func(a, b object) int { return strings.Compare(asString(a["name"]), asString(b["name"])) })
	}
	return respond(w, 200, groups)
}

func encodeCursor(id string) string { return base64.RawURLEncoding.EncodeToString([]byte(id)) }
func decodeCursor(input string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(input)
	if err != nil || !validID(string(raw)) {
		return 0, invalid("INVALID_ARGUMENT", "Invalid page token.")
	}
	return strconv.ParseInt(string(raw), 10, 64)
}

func (s *service) events(w http.ResponseWriter, r *http.Request, v viewer, doc document) error {
	ctx, db := r.Context(), s.db()
	cursor := int64(0)
	if token := r.URL.Query().Get("pageToken"); token != "" {
		var err error
		cursor, err = decodeCursor(token)
		if err != nil {
			return err
		}
	}
	size := queryInt(r, "pageSize", 20, 100)
	manage := v.can(ctx, documentsResource, "manage")
	visible := `'submit','resubmit','withdraw','cancel','approve','reject','done','return','auto_approve','empty_to_admin','transfer','branch','cc','read','unread','extension','comment','terminate'`
	if manage {
		visible += `,'hook_write'`
		if s.hookHost != nil {
			visible += `,'hook_outbox'`
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT e.id,e.run_id,r.seq,e.node_key,e.task_id,e.actor_id,e.action,e.data,e.at,r.version_id FROM approval_flow_events e JOIN approval_flow_runs r ON r.id=e.run_id WHERE r.document_id=? AND e.id>? AND e.action IN (`+visible+`) ORDER BY e.id LIMIT ?`, doc.ID, cursor, size+1)
	if err != nil {
		return err
	}
	type row struct {
		id, run, version int64
		seq              int
		node, actor      sql.NullString
		task             sql.NullInt64
		action, raw      string
		at               any
	}
	items := []row{}
	for rows.Next() {
		var item row
		if err := rows.Scan(&item.id, &item.run, &item.seq, &item.node, &item.task, &item.actor, &item.action, &item.raw, &item.at, &item.version); err != nil {
			rows.Close()
			return err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	meta := object{}
	if len(items) > size {
		items = items[:size]
		meta["nextPageToken"] = encodeCursor(id(items[size-1].id))
	}
	out := []object{}
	models := make(map[int64]workflow)
	var participantColumns []string
	if v.personal {
		participantColumns, err = stringRows(ctx, db, `SELECT DISTINCT t.node_key FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.assignee_id=? AND t.status NOT IN ('waiting','unassigned')`, doc.ID, v.id)
		if err != nil {
			return err
		}
	}
	for _, item := range items {
		var who object
		if item.actor.Valid {
			who, err = person(ctx, db, item.actor.String)
			if err != nil {
				return err
			}
		}
		model, ok := models[item.version]
		if !ok {
			def, err := findVersion(ctx, db, "id=?", item.version)
			if err != nil {
				return err
			}
			model, err = def.model()
			if err != nil {
				return err
			}
			models[item.version] = model
		}
		var name any
		if item.node.Valid {
			name = nodeName(model, item.node.String, v.locale)
		}
		var stored object
		if err := json.Unmarshal([]byte(item.raw), &stored); err != nil {
			return err
		}
		data := object{}
		for _, key := range []string{"comment", "reason", "target", "branch"} {
			if value, ok := stored[key]; ok {
				data[key] = value
			}
		}
		if item.action == "hook_write" || item.action == "hook_outbox" {
			for _, key := range []string{"operation", "dataAccess", "connection", "collection", "method", "function"} {
				if value, ok := stored[key]; ok {
					data[key] = value
				}
			}
		}
		if changes := asObject(stored["changes"]); len(changes) > 0 {
			columns := slices.Clone(participantColumns)
			if doc.Applicant == v.id && v.personal {
				columns = append(columns, applicantColumns(model, doc.Status)...)
			}
			if v.can(ctx, documentsResource, "view") {
				columns = append(columns, "start", "resubmit")
				for key := range model.Places {
					columns = append(columns, key)
				}
			}
			access := model.access(columns, "")
			filtered := object{}
			for field, change := range changes {
				if access[field] != "" {
					filtered[field] = change
				}
			}
			if len(filtered) > 0 {
				data["changes"] = filtered
			}
		}
		out = append(out, object{"id": id(item.id), "runId": id(item.run), "runSeq": item.seq, "nodeKey": nullString(item.node), "nodeName": name, "taskId": optionalID(item.task), "actor": who, "onBehalfOf": nil, "originalAssignee": nil, "signer": who, "viaAgent": false, "action": item.action, "data": data, "at": timestamp(item.at)})
	}
	return respondList(w, out, meta)
}
