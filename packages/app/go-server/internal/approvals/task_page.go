package approvals

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/authorization"
)

type ListPage struct{ items []summaryRelease }

type summaryRelease struct {
	task, document   string
	summary          object
	comment, ref, ui any
	title            string
}

func (p *ListPage) Complete(body *string) error {
	var envelope struct {
		Data []object `json:"data"`
		Meta object   `json:"meta"`
	}
	if body == nil || json.Unmarshal([]byte(*body), &envelope) != nil || envelope.Data == nil || len(envelope.Data) != len(p.items) {
		return errors.New("invalid approval list page")
	}
	for i, item := range envelope.Data {
		release := p.items[i]
		doc := item
		if release.task != "" {
			task := asObject(item["task"])
			doc = asObject(item["document"])
			if task["id"] != release.task || task["comment"] != nil || item["ui"] != nil {
				return errors.New("approval task identity mismatch")
			}
			item["ui"], task["comment"] = release.ui, release.comment
		}
		summary := asObject(doc["summary"])
		if doc["id"] != release.document || summary == nil || doc["refKey"] != nil || doc["title"] != "" {
			return errors.New("approval document identity mismatch")
		}
		for k, v := range release.summary {
			if _, ok := summary[k]; !ok {
				return errors.New("approval summary field mismatch")
			}
			summary[k] = v
		}
		doc["title"], doc["refKey"] = release.title, release.ref
	}
	p.items = nil
	*body = jsonText(envelope)
	return nil
}

type listVersion struct {
	def   version
	model workflow
}

func listVersions(ctx context.Context, tx *sql.Tx, query string, args ...any) (map[int64]listVersion, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,key,no,files FROM approval_flow_versions WHERE id IN (`+query+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	versions := map[int64]listVersion{}
	for rows.Next() {
		var def version
		var files string
		if err := rows.Scan(&def.ID, &def.Key, &def.No, &files); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(files), &def.Files); err != nil {
			return nil, err
		}
		model, err := def.model()
		if err != nil {
			return nil, err
		}
		versions[def.ID] = listVersion{def, model}
	}
	return versions, rows.Err()
}

func (d *Directory) Tasks(ctx context.Context, p *authorization.Permissions, q url.Values, locale, fallback string, result *ListPage) (object, error) {
	if d.service == nil {
		return nil, unavailable()
	}
	actor := p.Principal().ID
	if lang := q.Get("locale"); lang != "" {
		locale = lang
	}
	if fallback == "" {
		fallback = "en-US"
	}
	page, size, err := managementPage(q)
	if err != nil || page > 100000 {
		return nil, errors.New("invalid approval task page")
	}
	from := ` FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE t.assignee_id=?`
	args := []any{actor}
	box := q.Get("box")
	if box == "" {
		box = "pending"
	}
	switch box {
	case "pending":
		from += " AND t.status='pending'"
	case "done":
		from += " AND t.kind<>'cc'"
		switch q.Get("result") {
		case "approved":
			from += " AND t.status IN ('approved','done')"
		case "returned", "rejected":
			from += " AND t.status=?"
			args = append(args, q.Get("result"))
		default:
			from += " AND t.status IN ('approved','done','returned','rejected','transferred')"
		}
	case "cc":
		from += " AND t.kind='cc'"
		if q.Has("read") {
			if q.Get("read") == "true" {
				from += " AND t.status='read'"
			} else {
				from += " AND t.status='unread'"
			}
		}
	default:
		return nil, unavailable()
	}
	if key := q.Get("approvalKey"); key != "" {
		from += " AND t.approval_key=?"
		args = append(args, key)
	}
	if !q.Has("page") && q.Get("pageToken") != "" {
		cursor, valid := timelineCursor(q.Get("pageToken"))
		if !valid {
			return object{"invalidToken": true}, nil
		}
		from += " AND t.id<?"
		args = append(args, cursor)
	}
	tx, err := d.service.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if term := strings.TrimSpace(q.Get("q")); term != "" {
		from, args, err = titleSearch(ctx, tx, from, args, term, false)
		if err != nil {
			return nil, err
		}
	}
	meta := object{}
	limit, offset := size+1, 0
	if q.Has("page") {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*)"+from, args...).Scan(&count); err != nil {
			return nil, err
		}
		meta = object{"page": page, "pageSize": size, "total": count}
		limit, offset = size, (page-1)*size
	}
	stmt := `WITH inbox AS (SELECT t.*` + from + ` ORDER BY t.id DESC LIMIT ? OFFSET ?)
SELECT t.id,t.approval_key,t.node_key,t.kind,t.status,t.auto,t.comment,t.created_at,t.acted_at,t.work_started_at,t.parent_task_id,t.from_task_id,
 r.seq,r.version_id,r.status,r.current_node_key,r.revision_cause,r.initiator_id,r.revision,r.started_at,r.ended_at,r.title,r.localized_titles,
 d.id,d.data,d.ref_key,CASE WHEN t.status='transferred' THEN (SELECT next.assignee_id FROM approval_flow_tasks next WHERE next.from_task_id=t.id AND next.run_id=t.run_id AND next.node_run_id=t.node_run_id AND next.assignee_id IS NOT NULL ORDER BY next.id DESC LIMIT 1) END
 FROM inbox t JOIN approval_flow_runs r ON r.id=t.run_id JOIN approval_flow_documents d ON d.id=r.document_id ORDER BY t.id DESC`
	rows, err := tx.QueryContext(ctx, stmt, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type entry struct {
		t         task
		r         run
		doc       document
		initiator string
		recipient sql.NullString
	}
	var entries []entry
	var ids []int64
	people := []string{actor}
	for rows.Next() {
		if len(entries) == size {
			meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(jsonText(object{"id": id(entries[size-1].t.ID)})))
			break
		}
		var e entry
		t, r, doc := &e.t, &e.r, &e.doc
		var raw string
		var titles sql.NullString
		if err := rows.Scan(&t.ID, &t.Key, &t.Node, &t.Kind, &t.Status, &t.Auto, &t.Comment, &t.Created, &t.Acted, &t.WorkStarted, &t.Parent, &t.From, &r.Seq, &r.VersionID, &r.Status, &r.Current, &r.Cause, &e.initiator, &r.Revision, &r.Started, &r.Ended, &doc.Title, &titles, &doc.ID, &raw, &doc.Ref, &e.recipient); err != nil {
			return nil, err
		}
		if err := decodeStoredJSON(raw, &doc.Values); err != nil {
			return nil, err
		}
		if titles.Valid {
			if err := decodeStoredJSON(titles.String, &doc.LocalizedTitles); err != nil {
				return nil, err
			}
		}
		entries = append(entries, e)
		ids = append(ids, r.VersionID)
		people = append(people, e.initiator)
		if e.recipient.Valid {
			people = append(people, e.recipient.String)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	data := make([]object, 0, len(entries))
	refs := map[string]string{}
	out := object{"actor": actor, "box": box, "rows": data, "people": refs, "meta": meta}
	if len(entries) == 0 {
		return out, nil
	}
	versions, err := listVersions(ctx, tx, "SELECT CAST(value AS bigint) FROM jsonb_array_elements_text(CAST(? AS jsonb))", jsonText(ids))
	if err != nil {
		return nil, err
	}
	if err := approvalPeople(ctx, tx, people, refs); err != nil {
		return nil, err
	}
	for _, who := range people {
		if _, ok := refs[who]; !ok {
			refs[who] = who
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, e := range entries {
		t, r, doc := e.t, e.r, e.doc
		v, ok := versions[r.VersionID]
		if !ok || v.def.Key != t.Key {
			return nil, errors.New("missing approval task version")
		}
		m := v.model
		doc.Key = t.Key
		item, release := listSummary(m, doc, r, e.initiator, v.def.No, m.access(nil, t.Node), t.Node, locale, fallback)
		release.task, release.comment = id(t.ID), nullString(t.Comment)
		if (t.Status == "pending" || t.Status == "waiting") && v.def.Files["steps/"+t.Node+".tsx"] != "" {
			assets := object{}
			d.service.attachPage(ctx, assets, v.def, m, t.Node, "document/"+id(doc.ID), locale)
			release.ui = assets["ui"]
		}
		item["recipient"] = nullString(e.recipient)
		item["task"] = object{"id": release.task, "nodeKey": t.Node, "kind": t.Kind, "status": t.Status, "auto": nullString(t.Auto), "comment": nil, "createdAt": timestamp(t.Created), "actedAt": timestamp(t.Acted), "workStartedAt": timestamp(t.WorkStarted), "parentTaskId": optionalID(t.Parent), "fromTaskId": optionalID(t.From), "assigneeId": actor}
		result.items = append(result.items, release)
		data = append(data, item)
	}
	out["rows"] = data
	return out, nil
}

func listSummary(m workflow, doc document, r run, initiator string, versionNo int, access map[string]string, taskNode, locale, fallback string) (object, summaryRelease) {
	release := summaryRelease{document: id(doc.ID), ref: m.visibleReference(doc), summary: object{}, title: doc.Title}
	template := asString(m.Approval["title"])
	safe := true
	for _, language := range []string{locale, fallback} {
		if title, exists := doc.LocalizedTitles[language]; exists {
			release.title = title
			template, safe = asObject(m.Approval["localizedTitles"])[language].(string)
			break
		}
	}
	if !safe || !m.safeTemplate(template, true) {
		release.title = asString(m.card(doc.Key, locale)["name"]) + " #" + id(doc.ID)
	}
	values := object{}
	fields := []object{}
	for _, name := range stringsOf(m.Approval["summary"]) {
		if access[name] == "" {
			continue
		}
		field := m.field(name)
		if field == nil {
			continue
		}
		display := object{}
		for _, key := range []string{"name", "type", "title", "display", "widget", "values", "decimals", "currency", "unit", "trueLabel", "falseLabel", "grouping", "scale"} {
			if v, ok := field[key]; ok {
				display[key] = v
			}
		}
		fields = append(fields, display)
		values[name] = nil
		value := doc.Values[name]
		if text, ok := value.(string); ok && slices.Contains(stringsOf(field["values"]), text) {
			values[name] = text
		} else {
			release.summary[name] = value
		}
	}
	nodes := object{}
	for _, key := range []string{taskNode, r.Current.String} {
		if step := m.Places[key]; step != nil {
			label := step.Name
			if label == "" {
				label = key
			}
			targets := []string{"applicant"}
			if raw := step.Actions["return"]; raw != nil {
				targets = append([]string{}, stringsOf(raw)...)
			}
			nodes[key] = object{"name": label, "type": step.Type, "actions": object{"reject": step.Actions["reject"] != false, "return": targets, "approveNeedsComment": asBool(step.Actions["approveNeedsComment"])}}
		}
	}
	labels := map[string]map[string]string{}
	for _, lang := range []string{"en-US", locale} {
		if lang != "" {
			labels[lang] = m.texts(lang)
		}
	}
	item := object{
		"run":       object{"seq": r.Seq, "status": r.Status, "currentNodeKey": nullString(r.Current), "revisionCause": nullString(r.Cause), "initiatorId": initiator, "revision": r.Revision, "startedAt": timestamp(r.Started), "endedAt": timestamp(r.Ended), "documentId": release.document, "approvalKey": doc.Key},
		"versionNo": versionNo, "labels": labels, "nodes": nodes, "access": access,
		"values": values, "fields": fields, "approval": object{"name": m.Approval["name"], "icon": m.Approval["icon"], "summary": stringsOf(m.Approval["summary"])},
	}
	return item, release
}

func titleSearch(ctx context.Context, tx *sql.Tx, from string, args []any, term string, applicants bool) (string, []any, error) {
	digits := strings.TrimPrefix(term, "#")
	n, err := strconv.ParseInt(digits, 10, 64)
	if len(digits) > 19 || err != nil || n <= 0 || strings.Trim(digits, "0123456789") != "" {
		n = 0
	}
	matched, err := listVersions(ctx, tx, "SELECT DISTINCT r.version_id"+from+" AND strpos(lower(r.title),lower(?))>0", append(args, term)...)
	if err != nil {
		return "", nil, err
	}
	safe := []int64{}
	for key, v := range matched {
		if v.model.safeTemplate(asString(v.model.Approval["title"]), true) {
			safe = append(safe, key)
		}
	}
	from += ` AND (r.document_id=? OR (r.version_id IN (SELECT CAST(value AS bigint) FROM jsonb_array_elements_text(CAST(? AS jsonb))) AND strpos(lower(r.title),lower(?))>0)`
	args = append(args, n, jsonText(safe), term)
	if applicants {
		from += ` OR EXISTS (SELECT 1 FROM "user" u WHERE u.id=r.initiator_id AND strpos(lower(COALESCE(NULLIF(u.name,''),u.username)),lower(?))>0)`
		args = append(args, term)
	}
	return from + ")", args, nil
}
