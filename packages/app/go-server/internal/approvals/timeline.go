package approvals

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"nocobase.local/server/internal/authorization"
)

type Timeline struct{ events []eventRelease }
type eventRelease struct {
	id, run, action string
	data            object
}

func (t *Timeline) Complete(body *string) error {
	var result struct {
		Data []object `json:"data"`
		Meta object   `json:"meta"`
	}
	if body == nil || json.Unmarshal([]byte(*body), &result) != nil || result.Data == nil || len(result.Data) != len(t.events) {
		return errors.New("invalid approval timeline")
	}
	for i, e := range t.events {
		row := result.Data[i]
		if row["id"] != e.id || row["runId"] != e.run || row["action"] != e.action {
			return errors.New("unexpected approval event")
		}
		data := asObject(row["data"])
		if data == nil {
			return errors.New("invalid approval event payload")
		}
		for k, v := range e.data {
			data[k] = v
		}
	}
	t.events = nil
	*body = jsonText(result)
	return nil
}

func timelineCursor(token string) (int64, bool) {
	if token == "" {
		return 0, true
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(token, "+", "-"), "/", "_"), "="))
	var page object
	if err != nil || json.Unmarshal(raw, &page) != nil {
		return 0, false
	}
	key, _ := page["id"].(string)
	if key == "" || strings.Trim(key, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return 1<<63 - 1, true
	}
	return n, true
}

func (d *Directory) Events(ctx context.Context, rawID string, p *authorization.Permissions, query url.Values, locale string, result *Timeline) (object, error) {
	if d.service == nil || rawID == "" || strings.Trim(rawID, "0123456789") != "" {
		return nil, unavailable()
	}
	docID, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		docID = 0
	}
	actor := p.Principal().ID
	admin := p.Can(ctx, authorization.ActionAccess(documentsResource, "view"))
	manage := admin && p.Can(ctx, authorization.ActionAccess(documentsResource, "manage"))
	tx, err := d.service.host.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var status, applicantID string
	var started, hasRuns bool
	err = tx.QueryRowContext(ctx, `SELECT status,applicant_id,EXISTS(SELECT 1 FROM approval_flow_runs WHERE document_id=d.id AND initiator_id=?), EXISTS(SELECT 1 FROM approval_flow_runs WHERE document_id=d.id) FROM approval_flow_documents d WHERE id=?`, actor, docID).Scan(&status, &applicantID, &started, &hasRuns)
	if errors.Is(err, sql.ErrNoRows) {
		return object{"missing": true}, nil
	}
	if err != nil {
		return nil, err
	}
	columns, err := stringRows(ctx, tx, `SELECT DISTINCT t.node_key FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.assignee_id=?`, docID, actor)
	if err != nil {
		return nil, err
	}
	applicant := applicantID == actor || started
	if !admin && !applicant && len(columns) == 0 {
		return object{"denied": true}, nil
	}
	if !hasRuns {
		return object{"empty": true}, nil
	}
	after, valid := timelineCursor(query.Get("pageToken"))
	if !valid {
		return object{"invalidToken": true}, nil
	}
	_, size, err := managementPage(query)
	if err != nil {
		return nil, err
	}
	filter := ""
	if !manage {
		filter = ` AND e.action IN ('submit','resubmit','withdraw','cancel','approve','reject','done','return','auto_approve','empty_to_admin','transfer','branch','cc','read','unread','extension','comment','terminate','resolve')`
	}
	if d.service.hookHost == nil {
		filter += " AND e.action<>'hook_outbox'"
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.id,e.run_id,r.seq,e.node_key,e.task_id,e.actor_id,e.automated,e.action,e.at,e.data,r.version_id, CASE WHEN e.action IN ('submit','resubmit') THEN r.initial_data END FROM approval_flow_events e JOIN approval_flow_runs r ON r.id=e.run_id WHERE r.document_id=? AND e.id>?`+filter+" ORDER BY e.id LIMIT ?", docID, after, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type event struct {
		run, version  int64
		node, initial sql.NullString
		action, raw   string
		row           object
	}
	var items []event
	var users []string
	var signed []int64
	more := false
	for rows.Next() {
		if len(items) == size {
			more = true
			break
		}
		var e event
		var eventID int64
		var seq int
		var task sql.NullInt64
		var who sql.NullString
		var automated bool
		var at any
		if err := rows.Scan(&eventID, &e.run, &seq, &e.node, &task, &who, &automated, &e.action, &at, &e.raw, &e.version, &e.initial); err != nil {
			return nil, err
		}
		e.row = object{"id": id(eventID), "runId": id(e.run), "seq": seq, "nodeKey": nullString(e.node), "taskId": optionalID(task), "actorId": nullString(who), "action": e.action, "automated": automated, "at": timestamp(at)}
		items = append(items, e)
		if who.Valid {
			users = append(users, who.String)
			if task.Valid {
				switch e.action {
				case "approve", "reject", "done", "return":
					signed = append(signed, task.Int64)
				}
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	seats := []object{}
	if len(signed) > 0 {
		tasks, err := tx.QueryContext(ctx, `WITH RECURSIVE seats AS (
 SELECT t.id,t.run_id,t.assignee_id,t.from_task_id FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.id IN (SELECT CAST(value AS bigint) FROM jsonb_array_elements_text(CAST(? AS jsonb)))
 UNION SELECT t.id,t.run_id,t.assignee_id,t.from_task_id FROM approval_flow_tasks t JOIN seats s ON t.run_id=s.run_id AND t.id=s.from_task_id AND t.id<s.id
) SELECT id,assignee_id,from_task_id FROM seats`, docID, jsonText(signed))
		if err != nil {
			return nil, err
		}
		defer tasks.Close()
		for tasks.Next() {
			var k int64
			var who sql.NullString
			var prev sql.NullInt64
			if err := tasks.Scan(&k, &who, &prev); err != nil {
				return nil, err
			}
			seats = append(seats, object{"id": id(k), "assigneeId": nullString(who), "fromTaskId": optionalID(prev)})
			if who.Valid {
				users = append(users, who.String)
			}
		}
		if err := tasks.Err(); err != nil {
			return nil, err
		}
	}
	if query.Get("locale") != "" {
		locale = query.Get("locale")
	}
	names := map[int64]map[string]string{}
	access := map[int64]map[string]string{}
	shown := make([]object, 0, len(items))
	runs := map[string]object{}
	for _, e := range items {
		labels, ok := names[e.version]
		if !ok {
			def, err := findVersion(ctx, tx, "id=?", e.version)
			if err != nil {
				return nil, err
			}
			model, err := def.model()
			if err != nil {
				return nil, err
			}
			labels = map[string]string{}
			texts := model.texts(locale)
			for k, step := range model.Places {
				name := step.Name
				if name == "" {
					name = k
				}
				if translated := texts[name]; translated != "" {
					name = translated
				}
				if step.Type == "branch" && name == "node."+k {
					name = ""
				}
				labels[k] = name
			}
			names[e.version] = labels
			read := columns[:len(columns):len(columns)]
			if applicant {
				read = append(read, applicantColumns(model, status)...)
			}
			if admin {
				read = append(read, "start", "resubmit")
				for k := range model.Places {
					read = append(read, k)
				}
			}
			access[e.version] = model.access(read, "")
		}
		if e.node.Valid {
			name, ok := labels[e.node.String]
			if !ok {
				name = e.node.String
			}
			e.row["nodeName"] = name
		}
		runs[id(e.run)] = object{"id": id(e.run), "seq": e.row["seq"], "versionId": id(e.version)}
		var data object
		if err := decodeStoredJSON(e.raw, &data); err != nil {
			return nil, err
		}
		if data == nil {
			return nil, errors.New("invalid approval event data")
		}
		delete(data, "templateRef")
		delete(data, "initialValues")
		visible := access[e.version]
		if e.initial.Valid {
			var values object
			if err := decodeStoredJSON(e.initial.String, &values); err != nil {
				return nil, err
			}
			data["initialValues"] = visibleValues(values, visible)
		}
		if diff := asObject(data["changes"]); diff != nil {
			for name := range diff {
				if visible[name] == "" {
					delete(diff, name)
				}
			}
		}
		if e.action == "resolve" {
			own := manage || applicantID == actor
			hidden := !own && asString(data["subjectId"]) != ""
			for path := range asObject(data["variables"]) {
				if key, ok := strings.CutPrefix(path, "values."); ok {
					field, _, _ := strings.Cut(key, ".")
					hidden = hidden || visible[field] == ""
				} else if !own {
					hidden = true
				}
			}
			if hidden {
				attempt, ok := data["attempt"]
				data = object{}
				if ok {
					data["attempt"] = attempt
				}
			}
		}
		public := object{}
		for _, name := range []string{"onBehalfOf", "from", "to"} {
			if who := asString(data[name]); who != "" && (name == "onBehalfOf" || e.action == "transfer") {
				users = append(users, who)
				public[name] = who
				delete(data, name)
			}
		}
		if traces := asList(data["traces"]); e.action == "resolve" && len(traces) > 0 {
			publicTraces := make([]object, 0, len(traces))
			for _, raw := range traces {
				trace := asObject(raw)
				ids := stringsOf(trace["userIds"])
				if ids == nil {
					ids = []string{}
				}
				users = append(users, ids...)
				steps := []object{}
				for _, step := range asList(trace["steps"]) {
					s := asObject(step)
					clean := object{"label": asString(s["label"]), "note": asString(s["note"])}
					if ids, ok := s["userIds"].([]any); ok {
						values := stringsOf(ids)
						users = append(users, values...)
						clean["userIds"] = values
					}
					steps = append(steps, clean)
				}
				publicTraces = append(publicTraces, object{"condition": asString(trace["condition"]), "userIds": ids, "steps": steps})
			}
			public["traces"] = publicTraces
			delete(data, "traces")
		}
		e.row["payload"] = public
		shown = append(shown, e.row)
		result.events = append(result.events, eventRelease{asString(e.row["id"]), id(e.run), e.action, data})
	}
	people := map[string]string{}
	if err := approvalPeople(ctx, tx, users, people); err != nil {
		return nil, err
	}
	for _, u := range users {
		if _, found := people[u]; !found {
			people[u] = u
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	next := ""
	if more {
		next = base64.RawURLEncoding.EncodeToString([]byte(jsonText(object{"id": result.events[size-1].id})))
	}
	return object{"actor": actor, "canManage": manage, "rows": shown, "seats": seats, "runs": runs, "people": people, "next": next}, nil
}
