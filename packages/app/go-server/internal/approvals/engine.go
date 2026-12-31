package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/migration"
)

type document struct {
	ID                            int64
	Key, Applicant, Status, Title string
	Ref, Plugin                   sql.NullString
	Version, Run                  sql.NullInt64
	LifecycleVersion              int
	Values, Changes               object
	WriteBackResults              []object
	LocalizedTitles               map[string]string
	Created, Updated, Changed     any
}

type run struct {
	ID, DocumentID, VersionID int64
	Status                    string
	Current, Cause            sql.NullString
	Revision, Seq             int
	Initial                   object
	Started, Ended            any
	OperationAt               time.Time
}

type task struct {
	ID, RunID, NodeRunID        int64
	Key, Node, Kind, Status     string
	Assignee, Comment, Auto     sql.NullString
	Seq, Parent, From           sql.NullInt64
	CompletionMode              sql.NullString
	Created, Acted, WorkStarted any
}

func findDocument(ctx context.Context, db migration.Conn, key any) (document, error) {
	var doc document
	var raw string
	var localized, writeBack sql.NullString
	err := db.QueryRowContext(ctx, `SELECT id,approval_key,applicant_id,status,title,ref_key,version_id,run_id,lifecycle_version,data,created_at,updated_at,status_changed_at,plugin_source,CAST(localized_titles AS text),CAST(write_back_results AS text) FROM approval_flow_documents WHERE id=?`, key).Scan(&doc.ID, &doc.Key, &doc.Applicant, &doc.Status, &doc.Title, &doc.Ref, &doc.Version, &doc.Run, &doc.LifecycleVersion, &raw, &doc.Created, &doc.Updated, &doc.Changed, &doc.Plugin, &localized, &writeBack)
	if errors.Is(err, sql.ErrNoRows) {
		return doc, missing("DOCUMENT_NOT_FOUND", "The document no longer exists or cannot be seen.")
	}
	if err != nil {
		return doc, err
	}
	if localized.Valid {
		if err := decodeStoredJSON(localized.String, &doc.LocalizedTitles); err != nil {
			return doc, err
		}
	}
	if writeBack.Valid {
		if err := decodeStoredJSON(writeBack.String, &doc.WriteBackResults); err != nil {
			return doc, err
		}
	}
	return doc, json.Unmarshal([]byte(raw), &doc.Values)
}

func findRun(ctx context.Context, db migration.Conn, key any) (run, error) {
	var result run
	var raw string
	err := db.QueryRowContext(ctx, `SELECT id,document_id,version_id,status,current_node_key,revision_cause,revision,seq,initial_data,started_at,ended_at FROM approval_flow_runs WHERE id=?`, key).Scan(&result.ID, &result.DocumentID, &result.VersionID, &result.Status, &result.Current, &result.Cause, &result.Revision, &result.Seq, &raw, &result.Started, &result.Ended)
	if err != nil {
		return result, err
	}
	return result, json.Unmarshal([]byte(raw), &result.Initial)
}

const taskSelect = `SELECT id,run_id,node_run_id,approval_key,node_key,kind,status,assignee_id,comment,auto,seq,created_at,acted_at,work_started_at,parent_task_id,from_task_id,completion_mode FROM approval_flow_tasks `

type scanner interface{ Scan(...any) error }

func scanTask(row scanner) (task, error) {
	var t task
	err := row.Scan(&t.ID, &t.RunID, &t.NodeRunID, &t.Key, &t.Node, &t.Kind, &t.Status, &t.Assignee, &t.Comment, &t.Auto, &t.Seq, &t.Created, &t.Acted, &t.WorkStarted, &t.Parent, &t.From, &t.CompletionMode)
	return t, err
}
func tasks(ctx context.Context, db migration.Conn, where string, args ...any) ([]task, error) {
	rows, err := db.QueryContext(ctx, taskSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *service) canReadDocument(ctx context.Context, db migration.Conn, v viewer, doc document) (bool, error) {
	if v.can(ctx, documentsResource, "view") {
		return true, nil
	}
	return documentParticipant(ctx, db, v, doc)
}

func documentParticipant(ctx context.Context, db migration.Conn, v viewer, doc document) (bool, error) {
	if !v.personal {
		return false, nil
	}
	if doc.Applicant == v.id {
		return true, nil
	}
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE r.document_id=? AND t.assignee_id=? AND t.status NOT IN ('waiting','unassigned'))`, doc.ID, v.id).Scan(&exists)
	return exists, err
}

func documentVersion(ctx context.Context, db migration.Conn, doc document) (version, error) {
	if doc.Status != "draft" && doc.Version.Valid {
		return findVersion(ctx, db, "id=?", doc.Version.Int64)
	}
	flow, err := findFlow(ctx, db, doc.Key)
	if err != nil {
		return version{}, err
	}
	if flow.Current.Valid {
		return findVersion(ctx, db, "id=?", flow.Current.Int64)
	}
	if doc.Version.Valid {
		return findVersion(ctx, db, "id=?", doc.Version.Int64)
	}
	return version{}, missing("VERSION_NOT_FOUND", "The approval version no longer exists.")
}

func requestKey(input object) (string, error) {
	key := strings.TrimSpace(asString(input["requestId"]))
	if len(key) < 8 || len(key) > 128 {
		return "", invalid("INVALID_ARGUMENT", "A requestId of 8 to 128 characters is required.")
	}
	return key, nil
}

func requestReceipt(ctx context.Context, db migration.Conn, runID int64, key string) (string, object, error) {
	var operation, raw string
	err := db.QueryRowContext(ctx, `SELECT operation,CAST(response AS text) FROM approval_flow_requests WHERE run_id=? AND request_id=?`, runID, key).Scan(&operation, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var data object
	if err := decodeStoredJSON(raw, &data); err != nil {
		return "", nil, err
	}
	return operation, data, nil
}

func receipt(ctx context.Context, db migration.Conn, runID int64, key, op, digest string, legacy ...string) (int64, error) {
	operation, data, err := requestReceipt(ctx, db, runID, key)
	if err != nil || operation == "" {
		return 0, err
	}
	storedDigest := asString(data["digest"])
	matches := operation == op && (digest == "" || storedDigest == digest)
	if len(legacy) != 0 && operation == legacy[0] {
		matches = matches || len(legacy) == 1 || storedDigest == legacy[1]
	}
	if !matches {
		return 0, reusedRequest()
	}
	if documentID := int64(intParam(asString(data["documentId"]))); documentID != 0 {
		return documentID, nil
	}
	return runID, nil
}

func reusedRequest() error {
	return conflict("REQUEST_ID_REUSED", "This request cannot be confirmed. Check your documents before trying again.")
}

func lifecycleRequest(ctx context.Context, db migration.Conn, doc document, key, action, actor string) (object, error) {
	var operation, owner, request, raw string
	err := db.QueryRowContext(ctx, `SELECT transition,actor_id,request_id,CAST(input AS text) FROM approval_flow_transitions WHERE lifecycle=? AND record_id=? AND request_key=?`, lifecycleName, id(doc.ID), key).Scan(&operation, &owner, &request, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if operation != action || owner != actor || request != key {
		return nil, reusedRequest()
	}
	var stored object
	if err := decodeStoredJSON(raw, &stored); err != nil {
		return nil, err
	}
	return asObject(stored), nil
}

func recordReceipt(ctx context.Context, db migration.Conn, runID, documentID int64, key, op, digest string) error {
	return saveReceipt(ctx, db, runID, key, op, object{"documentId": id(documentID), "digest": digest})
}

func saveReceipt(ctx context.Context, db migration.Conn, runID int64, key, operation string, response object) error {
	_, err := db.ExecContext(ctx, `INSERT INTO approval_flow_requests (run_id,request_id,operation,response,created_at) VALUES (?,?,?,?,?)`, runID, key, operation, jsonText(response), now())
	return err
}

func addEvent(ctx context.Context, db migration.Conn, runID int64, nodeKey string, taskID any, actor string, automated bool, action string, data object) error {
	if data == nil {
		data = object{}
	}
	_, err := db.ExecContext(ctx, `INSERT INTO approval_flow_events (run_id,node_key,task_id,actor_id,automated,action,data,at) VALUES (?,?,?,?,?,?,?,?)`, runID, nullable(nodeKey), taskID, nullable(actor), automated, action, jsonText(data), now())
	return err
}

func transition(ctx context.Context, db migration.Conn, doc *document, kind, to, actor, key string, input object) error {
	if input == nil {
		input = object{}
	}
	if key == "" {
		key = uuid.NewString()
	}
	at := now()
	from := doc.Status
	doc.LifecycleVersion++
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_documents SET status=?,status_changed_at=?,updated_at=?,lifecycle_version=? WHERE id=?`, to, at, at, doc.LifecycleVersion, doc.ID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO approval_flow_transitions (lifecycle,record_id,transition,"from","to",actor_id,input,at,version,request_id,request_key) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, lifecycleName, id(doc.ID), kind, from, to, actor, jsonText(input), at, doc.LifecycleVersion, key, key); err != nil {
		return err
	}
	doc.Status = to
	return nil
}

func storeValues(ctx context.Context, db migration.Conn, doc document, model workflow, locale string) error {
	who, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return err
	}
	title := nameForDocument(model, doc, who, doc.Values, locale)
	_, err = db.ExecContext(ctx, `UPDATE approval_flow_documents SET title=?,data=?,updated_at=? WHERE id=?`, title, jsonText(doc.Values), now(), doc.ID)
	return err
}
func (s *service) intercept(ctx context.Context, db migration.Conn, doc *document, def version, model workflow, input hookInput) (hookResult, error) {
	input.before = true
	if input.event == "beforeStart" {
		input.run.Seq++
	}
	result, err := s.runHook(ctx, db, doc, def, model, input)
	if err != nil {
		return result, err
	}
	edited := doc.Values
	if len(result.Set) > 0 {
		doc.Values = maps.Clone(edited)
		maps.Copy(doc.Values, result.Set)
	}
	doc.Changes = fieldChanges(input.previous, edited, doc.Values)
	return result, nil
}

func (s *service) beginRun(ctx context.Context, db migration.Conn, actor viewer, doc *document, def version, model workflow, action, key string, previous run, original, transitionInput object) error {
	column := "start"
	if action == "resubmit" {
		column = "resubmit"
	}
	at := now()
	previous.OperationAt = at
	if _, err := s.intercept(ctx, db, doc, def, model, hookInput{event: "beforeStart", column: column, action: action, actor: actor, run: previous, previous: original}); err != nil {
		return err
	}
	if transitionInput == nil {
		transitionInput = object{"approvalKey": doc.Key, "versionId": id(def.ID)}
	}
	if err := transition(ctx, db, doc, action, "running", actor.id, key, transitionInput); err != nil {
		return err
	}
	applicant, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return err
	}
	locale := s.host.Config.DefaultLocale
	if locale == "" {
		locale = "en-US"
	}
	doc.Title = model.renderTitle(asString(model.Approval["title"]), doc.Key, doc.Values, applicant, doc.ID, locale)
	localized := asObject(model.Approval["localizedTitles"])
	var titleSnapshot any
	if len(localized) != 0 {
		titles := make(map[string]string, len(localized))
		for language, source := range localized {
			titles[language] = model.renderTitle(asString(source), doc.Key, doc.Values, applicant, doc.ID, language)
		}
		titleSnapshot = jsonText(titles)
	}
	if !doc.Ref.Valid {
		if rendered := model.templateReference(doc.Values); rendered != "" {
			if len(rendered) > 255 {
				return invalid("INVALID_ARGUMENT", "The document reference is longer than 255 characters.")
			}
			doc.Ref = sql.NullString{String: rendered, Valid: true}
		}
	}
	run := run{DocumentID: doc.ID, VersionID: def.ID, Status: "running", Seq: previous.Seq + 1, Initial: doc.Values, Started: at, OperationAt: at}
	if previous.ID != 0 {
		if _, err := db.ExecContext(ctx, `UPDATE approval_flow_runs SET latest=false WHERE document_id=? AND latest=true`, doc.ID); err != nil {
			return err
		}
	}
	raw := jsonText(doc.Values)
	if run.ID, err = insertApprovalID(ctx, db, `INSERT INTO approval_flow_runs (approval_key,version_id,document_id,record_version,seq,latest,initiator_id,status,cursor,title,localized_titles,initial_data,started_at) VALUES (?,?,?,?,?,true,?,'running','[]',?,?,?,?)`, doc.Key, def.ID, doc.ID, doc.LifecycleVersion, run.Seq, doc.Applicant, doc.Title, titleSnapshot, raw, at); err != nil {
		return err
	}
	doc.Run = sql.NullInt64{Int64: run.ID, Valid: true}
	doc.Version = sql.NullInt64{Int64: def.ID, Valid: true}
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_documents SET version_id=?,run_id=?,ref_key=?,title=?,localized_titles=?,data=?,updated_at=? WHERE id=?`, def.ID, run.ID, doc.Ref, doc.Title, titleSnapshot, raw, at, doc.ID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_versions SET first_used_at=? WHERE id=? AND first_used_at IS NULL`, at, def.ID); err != nil {
		return err
	}
	details := object{}
	if len(doc.Changes) != 0 {
		details["changes"] = doc.Changes
	}
	if err := addEvent(ctx, db, run.ID, "", nil, actor.id, false, action, details); err != nil {
		return err
	}
	if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "afterStart", action: action, actor: actor, run: run}); err != nil {
		return err
	}
	return s.advance(ctx, db, doc, &run, model, def, actor, "", "")
}

func (s *service) branchChoice(ctx context.Context, node *node, values, applicant, steps, relationKeys object) (*branch, error) {
	var fallback *branch
	if len(node.Branches) > 0 {
		fallback = &node.Branches[len(node.Branches)-1]
	}
	for index := range node.Branches {
		route := &node.Branches[index]
		if route.Else {
			fallback = route
			continue
		}
		if route.When == "" {
			continue
		}
		raw, err := s.conditions.Call(ctx, json.RawMessage(jsonText(object{"expression": route.When, "values": values, "applicant": applicant, "steps": steps, "relationKeys": relationKeys})))
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		if string(raw) == "true" {
			return route, nil
		}
	}
	return fallback, nil
}

func stepContext(ctx context.Context, db migration.Conn, runID int64) (object, error) {
	rows, err := db.QueryContext(ctx, `SELECT node_key,outcome,CAST(ext AS text) FROM approval_flow_node_runs WHERE run_id=? AND status='completed' ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := object{}
	for rows.Next() {
		var key string
		var result, ext sql.NullString
		if err := rows.Scan(&key, &result, &ext); err != nil {
			return nil, err
		}
		value := object{}
		if ext.Valid {
			if err := decodeStoredJSON(ext.String, &value); err != nil {
				return nil, err
			}
		}
		value["outcome"] = result.String
		out[key] = value
	}
	return out, rows.Err()
}

func (s *service) advance(ctx context.Context, db migration.Conn, doc *document, r *run, model workflow, def version, actor viewer, after, restart string) error {
	steps, err := stepContext(ctx, db, r.ID)
	if err != nil {
		return err
	}
	applicant, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return err
	}
	started := after == "" && restart == ""
	relationKeys := model.relationKeys()
	var visit func([]*node, []string) (bool, error)
	visit = func(nodes []*node, prefix []string) (bool, error) {
		for _, step := range nodes {
			cursor := append(slices.Clone(prefix), step.Key)
			if step.Type == "branch" {
				var route *branch
				if previous := asString(asObject(steps[step.Key])["outcome"]); previous != "" && (!started || restart != "") {
					for index := range step.Branches {
						if step.Branches[index].Key == previous {
							route = &step.Branches[index]
							break
						}
					}
				} else {
					route, err = s.branchChoice(ctx, step, doc.Values, applicant, steps, relationKeys)
					if err != nil {
						return false, err
					}
					if started {
						var outcome string
						if route != nil {
							outcome = route.Key
						}
						if _, err := insertNodeRun(ctx, db, r.ID, step, "completed", outcome, doc.Values); err != nil {
							return false, err
						}
						steps[step.Key] = object{"outcome": outcome, "values": doc.Values}
						if err := addEvent(ctx, db, r.ID, step.Key, nil, "", true, "branch", object{"branch": nullable(outcome)}); err != nil {
							return false, err
						}
					}
				}
				if route != nil {
					wait, err := visit(route.Nodes, append(cursor, route.Key))
					if err != nil || wait {
						return wait, err
					}
				}
				continue
			}
			if !started {
				if step.Key == after {
					started = true
					continue
				}
				if step.Key != restart {
					continue
				}
				started = true
			}
			switch step.Type {
			case "cc":
				people, err := resolvePeople(ctx, db, def.Env, step.Key, step.To, doc.Applicant)
				if err != nil {
					return false, err
				}
				nodeRun, err := insertNodeRun(ctx, db, r.ID, step, "completed", "approved", doc.Values)
				if err != nil {
					return false, err
				}
				for _, uid := range people {
					taskID, err := insertTask(ctx, db, doc.Key, r.ID, nodeRun, step.Key, uid, "cc", "unread", nil)
					if err != nil {
						return false, err
					}
					if err := s.queueNotice(ctx, db, *doc, *r, model, "cc", step.Key, uid, taskID); err != nil {
						return false, err
					}
				}
				if err := addEvent(ctx, db, r.ID, step.Key, nil, "", true, "cc", object{"users": people}); err != nil {
					return false, err
				}
				if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + step.Key + ".afterEnter", actor: actor, run: *r, nodeRun: nodeRun}); err != nil {
					return false, err
				}
				if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + step.Key + ".afterLeave", outcome: "approved", actor: actor, run: *r, nodeRun: nodeRun}); err != nil {
					return false, err
				}
				steps[step.Key] = object{"outcome": "approved", "values": doc.Values}
			case "approve", "handle":
				people, err := resolvePeople(ctx, db, def.Env, step.Key, step.Assignee, doc.Applicant)
				if err != nil {
					return false, err
				}
				if len(people) == 0 {
					name := step.Name
					if name == "" {
						name = step.Key
					}
					label := model.readableStepName(step, actor.locale)
					return false, apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "approvalFlows", Reason: "NO_ASSIGNEE",
						Message:  fmt.Sprintf(`Step "%s" has no active assignees. Check role members or copy the version to configure people.`, label),
						Metadata: object{"nodeKey": step.Key, "nodeName": name, "stepName": label}})
				}
				nodeRun, err := insertNodeRun(ctx, db, r.ID, step, "active", "", nil)
				if err != nil {
					return false, err
				}
				for index, uid := range people {
					status := "pending"
					var order any
					if sequential(step) {
						order = index + 1
						if index > 0 {
							status = "waiting"
						}
					}
					if _, err := insertTask(ctx, db, doc.Key, r.ID, nodeRun, step.Key, uid, "main", status, order); err != nil {
						return false, err
					}
				}
				if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + step.Key + ".afterEnter", actor: actor, run: *r, nodeRun: nodeRun}); err != nil {
					return false, err
				}
				outcome, err := s.settleWorkNode(ctx, db, doc, *r, def, model, actor, step, nodeRun, true)
				if err != nil {
					return false, err
				}
				if outcome != "" {
					steps[step.Key] = object{"outcome": outcome, "values": doc.Values}
					continue
				}
				_, err = db.ExecContext(ctx, `UPDATE approval_flow_runs SET cursor=?,current_node_key=? WHERE id=?`, jsonText(cursor), step.Key, r.ID)
				return true, err
			default:
				return false, state("FEATURE_UNAVAILABLE", "This workflow uses an unavailable node type: "+step.Type)
			}
		}
		return false, nil
	}
	wait, err := visit(model.Nodes, nil)
	if err != nil || wait {
		return err
	}
	if !started {
		return state("INVALID_RETURN_TARGET", "The step is not in the visited workflow path.")
	}
	return s.finish(ctx, db, doc, *r, def, model, actor, "approve", "approved", "", "", false)
}

func sequential(step *node) bool { return step.Mode == "seq" || step.Mode == "all" && step.Sequential }
func insertNodeRun(ctx context.Context, db migration.Conn, runID int64, step *node, status, outcome string, values object) (int64, error) {
	at := now()
	var ended any
	var ext any
	if status == "completed" {
		ended = at
	}
	if values != nil {
		ext = jsonText(object{"values": values})
	}
	if approvalOracle(db) {
		// Oracle's RETURNING clause requires VALUES. The document lock also
		// serializes attempt allocation for its run.
		var attempt int
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt),0)+1 FROM approval_flow_node_runs WHERE run_id=? AND node_key=?`, runID, step.Key).Scan(&attempt); err != nil {
			return 0, err
		}
		return insertApprovalID(ctx, db, `INSERT INTO approval_flow_node_runs (run_id,node_key,node_type,attempt,status,outcome,ext,started_at,ended_at) VALUES (?,?,?,?,?,?,?,?,?)`, runID, step.Key, step.Type, attempt, status, nullable(outcome), ext, at, ended)
	}
	id, err := insertApprovalID(ctx, db, `INSERT INTO approval_flow_node_runs (run_id,node_key,node_type,attempt,status,outcome,ext,started_at,ended_at) SELECT ?,?,?,COALESCE(MAX(attempt),0)+1,?,?,?,?,? FROM approval_flow_node_runs WHERE run_id=? AND node_key=?`, runID, step.Key, step.Type, status, nullable(outcome), ext, at, ended, runID, step.Key)
	return id, err
}

func insertTask(ctx context.Context, db migration.Conn, key string, runID, nodeRunID int64, node, assignee, kind, status string, seq any) (int64, error) {
	at := now()
	var started any
	if status == "pending" {
		started = at
	}
	id, err := insertApprovalID(ctx, db, `INSERT INTO approval_flow_tasks (run_id,node_run_id,approval_key,node_key,kind,assignee_id,status,seq,work_started_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`, runID, nodeRunID, key, node, kind, nullable(assignee), status, seq, started, at, at)
	return id, err
}

// settleWorkNode lets automatic decisions and sequential activation use the same verdict as the hooks.
func (s *service) settleWorkNode(ctx context.Context, db migration.Conn, doc *document, r run, def version, model workflow, actor viewer, step *node, nodeRun int64, entering bool) (string, error) {
	outcome := "approved"
	if step.Type == "handle" {
		outcome = "done"
	}
	for {
		seats, err := tasks(ctx, db, `WHERE node_run_id=? ORDER BY id`, nodeRun)
		if err != nil {
			return "", err
		}
		verdict := nodeVerdict(step, seats, 0, "")
		if verdict["kind"] == "pass" {
			return outcome, s.finishNode(ctx, db, doc, r, def, model, actor, step.Key, nodeRun, outcome, "")
		}
		changed := false
		for _, seat := range seats {
			if seat.Kind != "main" || seat.Status != "pending" || seat.Assignee.String != doc.Applicant || model.Settings["onApplicant"] != "autoApprove" {
				continue
			}
			if _, err := db.ExecContext(ctx, `UPDATE approval_flow_tasks SET status=?,auto='applicant',acted_at=?,updated_at=? WHERE id=?`, outcome, r.OperationAt, r.OperationAt, seat.ID); err != nil {
				return "", err
			}
			if err := addEvent(ctx, db, r.ID, step.Key, seat.ID, "", true, "auto_approve", object{"reason": "applicant"}); err != nil {
				return "", err
			}
			if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + step.Key + ".afterAct", action: "autoApprove", actor: actor, run: r, nodeRun: nodeRun, task: seat, auto: "applicant", system: true}); err != nil {
				return "", err
			}
			changed = true
			break
		}
		if changed {
			continue
		}
		activated, _ := verdict["activate"].([]string)
		for _, seat := range seats {
			if !slices.Contains(activated, id(seat.ID)) {
				continue
			}
			if _, err := db.ExecContext(ctx, `UPDATE approval_flow_tasks SET status='pending',work_started_at=?,updated_at=? WHERE id=?`, r.OperationAt, r.OperationAt, seat.ID); err != nil {
				return "", err
			}
			changed = true
		}
		if changed {
			// A newly active applicant can close the node before any notice is sent.
			entering = true
			continue
		}
		if entering {
			for _, seat := range seats {
				if seat.Status == "pending" && seat.Assignee.Valid {
					if err := s.queueNotice(ctx, db, *doc, r, model, "todo", step.Key, seat.Assignee.String, seat.ID); err != nil {
						return "", err
					}
				}
			}
		}
		return "", nil
	}
}

func endNode(ctx context.Context, db migration.Conn, nodeRun int64, outcome string, values object) error {
	at := now()
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_node_runs SET status='completed',outcome=?,ext=?,ended_at=? WHERE id=?`, outcome, jsonText(object{"values": values}), at, nodeRun); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE approval_flow_tasks SET status='cancelled',updated_at=? WHERE node_run_id=? AND status IN ('pending','waiting','unassigned')`, at, nodeRun)
	return err
}

func (s *service) finishNode(ctx context.Context, db migration.Conn, doc *document, r run, def version, model workflow, actor viewer, nodeKey string, nodeRun int64, outcome, target string) error {
	if outcome == "returned" {
		if _, err := db.ExecContext(ctx, `UPDATE approval_flow_node_runs SET status='cancelled',ended_at=? WHERE id=?`, now(), nodeRun); err != nil {
			return err
		}
	} else if err := endNode(ctx, db, nodeRun, outcome, doc.Values); err != nil {
		return err
	}
	if outcome == "done" {
		outcome = "approved"
	}
	_, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + nodeKey + ".afterLeave", outcome: outcome, actor: actor, run: r, nodeRun: nodeRun, target: target})
	return err
}

func (s *service) finish(ctx context.Context, db migration.Conn, doc *document, r run, def version, model workflow, actor viewer, kind, status, key, comment string, skipHooks bool) error {
	initiator := actor.id
	if initiator == "" {
		initiator = doc.Applicant
	}
	at := now()
	if err := transition(ctx, db, doc, kind, status, initiator, key, nil); err != nil {
		return err
	}
	cause := ""
	if status == "returned" {
		cause = kind
	}
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_runs SET status=?,revision_cause=?,current_node_key=NULL,ended_at=? WHERE id=?`, status, nullable(cause), at, r.ID); err != nil {
		return err
	}
	var leavingNode int64
	if !skipHooks && r.Current.Valid && def.Files["hooks/node."+r.Current.String+".afterLeave.ts"] != "" {
		err := db.QueryRowContext(ctx, `SELECT id FROM approval_flow_node_runs WHERE run_id=? AND node_key=? AND status='active'`, r.ID, r.Current.String).Scan(&leavingNode)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_node_runs SET status='cancelled',ended_at=? WHERE run_id=? AND status='active'`, at, r.ID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE approval_flow_tasks SET status='cancelled',updated_at=? WHERE run_id=? AND status IN ('pending','waiting','unassigned')`, at, r.ID); err != nil {
		return err
	}
	if leavingNode != 0 {
		outcome := "cancelled"
		if kind == "reject" {
			outcome = "rejected"
		}
		if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "node." + r.Current.String + ".afterLeave", outcome: outcome, actor: actor, run: r, nodeRun: leavingNode}); err != nil {
			return err
		}
	}
	if !skipHooks && status != "returned" {
		if _, err := s.runHook(ctx, db, doc, def, model, hookInput{event: "afterEnd", outcome: status, actor: actor, run: r, comment: comment}); err != nil {
			return err
		}
	}
	if kind != "withdraw" && (status == "approved" || status == "rejected" || status == "returned" || status == "terminated") {
		return s.queueNotice(ctx, db, *doc, r, model, status, "", doc.Applicant, 0)
	}
	return nil
}

func (s *service) startRoute(w http.ResponseWriter, req *http.Request, v viewer, key, kind string) error {
	if kind == "startForm" && !s.standalone {
		return unavailable()
	}
	ctx, db := req.Context(), s.db()
	if !v.personal {
		return denied()
	}
	if kind == "documents" && req.Method == http.MethodPost {
		return s.createDocument(w, req, v, key)
	}
	if kind == "relationOptions" && req.Method == http.MethodGet {
		return s.relationOptions(w, req, v, key)
	}
	def, model, err := s.live(ctx, db, key, v)
	if err != nil {
		return err
	}
	switch kind {
	case "startForm":
		if req.Method != http.MethodGet {
			return unavailable()
		}
		data := model.card(key, v.locale)
		data["viewerId"], data["versionId"], data["revision"], data["versionNo"] = v.id, id(def.ID), def.Revision, def.No
		fields := model.fieldViews(model.access(nil, "start"), v.locale)
		for _, field := range fields {
			if value, defined := fieldDefault(model.field(asString(field["name"])), v.id, v.zone); defined {
				field["defaultValue"] = value
			}
		}
		data["fields"], data["draftAllowed"] = fields, model.Start["draft"] != false
		if requestID := req.URL.Query().Get("requestId"); requestID != "" {
			var raw string
			err := db.QueryRowContext(ctx, `SELECT CAST(response AS text) FROM approval_flow_requests WHERE run_id=0 AND request_id=? AND operation=?`, requestID, "start:"+key+":"+v.id).Scan(&raw)
			if err == nil {
				var saved object
				if err := decodeStoredJSON(raw, &saved); err != nil {
					return err
				}
				data["createdDocumentId"] = saved["documentId"]
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if draftID := req.URL.Query().Get("draftId"); draftID != "" {
			if !validID(draftID) {
				return invalid("INVALID_ARGUMENT", "Invalid draft identifier.")
			}
			doc, err := findDocument(ctx, db, draftID)
			if err != nil {
				return err
			}
			if doc.Applicant != v.id || doc.Key != key || doc.Status != "draft" {
				return denied()
			}
		}
		s.attachPage(ctx, data, def, model, "start", "start/"+key, v.locale)
		return respond(w, 200, data)
	case "previewPath":
		if req.Method != http.MethodPost {
			return unavailable()
		}
		input, err := body(w, req)
		if err != nil {
			return err
		}
		if expected := asString(input["versionId"]); expected != "" && expected != id(def.ID) || input["revision"] != nil && asInt(input["revision"]) != def.Revision {
			return conflict("DOCUMENT_CHANGED", "The approval definition changed. Refresh the form.")
		}
		values := object{}
		if draftID := asString(input["draftId"]); draftID != "" {
			if !validID(draftID) {
				return invalid("INVALID_ARGUMENT", "Invalid draft identifier.")
			}
			doc, err := findDocument(ctx, db, draftID)
			if err != nil {
				return err
			}
			if doc.Applicant != v.id || doc.Key != key || doc.Status != "draft" {
				return denied()
			}
			values, _ = model.withoutRemoved(doc.Values)
		}
		initDefaults(model.Fields, values, v.id, v.zone)
		if err := s.applyForm(ctx, db, v, model, values, asObject(input["values"]), "start", false); err != nil {
			return err
		}
		steps, err := s.preview(ctx, db, model, def, values, v)
		if err != nil {
			return err
		}
		return respond(w, 200, steps)
	}
	return unavailable()
}

func (s *service) preview(ctx context.Context, db migration.Conn, model workflow, def version, values object, v viewer) ([]object, error) {
	result := []object{}
	applicant, err := person(ctx, db, v.id)
	if err != nil {
		return nil, err
	}
	relationKeys := model.relationKeys()
	var visit func([]*node) error
	visit = func(nodes []*node) error {
		for _, step := range nodes {
			if step.Type == "branch" {
				route, err := s.branchChoice(ctx, step, values, applicant, object{}, relationKeys)
				if err != nil {
					return err
				}
				if route != nil {
					if err := visit(route.Nodes); err != nil {
						return err
					}
				}
				continue
			}
			selection := step.Assignee
			if step.Type == "cc" {
				selection = step.To
			}
			ids, err := resolvePeople(ctx, db, def.Env, step.Key, selection, v.id)
			if err != nil {
				return err
			}
			assignees := []object{}
			for _, uid := range ids {
				who, err := person(ctx, db, uid)
				if err != nil {
					return err
				}
				if who != nil {
					assignees = append(assignees, who)
				}
			}
			name := step.Name
			if name == "" {
				name = step.Key
			}
			item := object{"nodeKey": step.Key, "name": model.text(name, v.locale), "type": step.Type, "assignees": assignees}
			if step.Description != "" {
				item["description"] = model.text(step.Description, v.locale)
			}
			if len(assignees) == 0 && step.Type != "cc" {
				item["empty"] = "fail"
			}
			result = append(result, item)
		}
		return nil
	}
	err = visit(model.Nodes)
	return result, err
}

func (s *service) createDocument(w http.ResponseWriter, r *http.Request, v viewer, key string) error {
	ctx := r.Context()
	input, err := body(w, r)
	if err != nil {
		return err
	}
	if err := allowKeys(input, "versionId", "revision", "values", "submit", "refKey", "requestId"); err != nil {
		return err
	}
	request, err := requestKey(input)
	if err != nil {
		return err
	}
	submit, ok := input["submit"].(bool)
	if !ok || !validID(asString(input["versionId"])) || !validRevision(input["revision"]) {
		return invalid("INVALID_ARGUMENT", "Version, revision, and submit are required.")
	}
	if reviewed, err := findVersion(ctx, s.db(), "id=? AND key=?", asString(input["versionId"]), key); err == nil {
		v, err = s.prepareApprovalData(ctx, v, reviewed)
		if err != nil {
			return err
		}
	}
	var documentID int64
	op := "start:" + key + ":" + v.id
	digest := sha(jsonText(object{"versionId": input["versionId"], "revision": input["revision"], "values": asObject(input["values"]), "refKey": input["refKey"], "submit": submit}))
	err = s.mutate(ctx, func(tx migration.Conn) error {
		var flowID int64
		lock := `UPDATE approval_flows SET updated_at=updated_at WHERE key=? RETURNING id`
		if approvalMySQL(tx) || approvalOracle(tx) {
			lock = `SELECT id FROM approval_flows WHERE key=? FOR UPDATE`
		}
		if err := tx.QueryRowContext(ctx, lock, key).Scan(&flowID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return missing("APPROVAL_FLOW_NOT_FOUND", "There is no approval with this key.")
			}
			return err
		}
		if prior, err := receipt(ctx, tx, 0, request, op, digest, op, sha(jsonText(input))); err != nil || prior != 0 {
			documentID = prior
			return err
		}
		def, model, err := s.live(ctx, tx, key, v)
		if err != nil {
			return err
		}
		if id(def.ID) != asString(input["versionId"]) || def.Revision != asInt(input["revision"]) {
			return conflict("DOCUMENT_CHANGED", "The approval definition changed. Refresh the form.")
		}
		if !submit && model.Start["draft"] == false {
			return state("ACTION_NOT_ALLOWED", "This approval does not keep drafts.")
		}
		values := object{}
		initDefaults(model.Fields, values, v.id, v.zone)
		if err := s.applyForm(ctx, tx, v, model, values, asObject(input["values"]), "start", submit); err != nil {
			return err
		}
		ref := asString(input["refKey"])
		if len(ref) > 255 {
			return invalid("INVALID_ARGUMENT", "The document reference is longer than 255 characters.")
		}
		at := now()
		var doc document
		if documentID, err = insertApprovalID(ctx, tx, `INSERT INTO approval_flow_documents (approval_key,ref_key,applicant_id,status,status_changed_at,lifecycle,title,data,created_at,updated_at) VALUES (?,?,?,'draft',?,?,?,?,?,?)`, key, nullable(ref), v.id, at, lifecycleName, asString(model.card(key, v.locale)["name"]), jsonText(values), at, at); err != nil {
			return err
		}
		doc, err = findDocument(ctx, tx, documentID)
		if err != nil {
			return err
		}
		if err := bindAttachments(ctx, tx, doc.ID, v.id, doc.Values); err != nil {
			return err
		}
		if submit {
			if err := s.beginRun(ctx, tx, v, &doc, def, model, "submit", request, run{}, object{}, nil); err != nil {
				return err
			}
		} else if err := storeValues(ctx, tx, doc, model, v.locale); err != nil {
			return err
		}
		return recordReceipt(ctx, tx, 0, documentID, request, op, digest)
	})
	if err != nil {
		return err
	}
	s.dispatchNotices(ctx, documentID)
	return s.respondDocument(w, r, v, documentID, 201)
}
