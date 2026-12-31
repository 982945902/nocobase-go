package approvals

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/migration"
)

func (s *service) documentRoute(w http.ResponseWriter, r *http.Request, v viewer, parts []string) error {
	ctx, db := r.Context(), s.db()
	if len(parts) == 0 && r.Method == http.MethodGet {
		if !s.standalone {
			return unavailable()
		}
		return s.listDocuments(w, r, v)
	}
	if len(parts) == 0 {
		return unavailable()
	}
	doc, err := findDocument(ctx, db, parts[0])
	if err != nil {
		return err
	}
	visible, err := s.canReadDocument(ctx, db, v, doc)
	if err != nil {
		return err
	}
	if !visible {
		return notParticipant()
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		return s.respondDocument(w, r, v, doc.ID, 200)
	}
	if len(parts) == 2 && parts[1] == "events" && r.Method == http.MethodGet {
		if !s.standalone {
			return unavailable()
		}
		return s.events(w, r, v, doc)
	}
	if len(parts) == 3 && parts[1] == "files" && r.Method == http.MethodGet {
		return s.download(w, r, doc, parts[2])
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if !v.personal || doc.Applicant != v.id {
			return denied()
		}
		err := s.mutate(ctx, func(tx migration.Conn) error {
			if err := s.lockRow(ctx, tx, "approval_flow_documents", doc.ID); err != nil {
				return err
			}
			current, err := findDocument(ctx, tx, doc.ID)
			if err != nil {
				return err
			}
			if current.Status != "draft" {
				return state("INVALID_DOCUMENT_STATE", "Only a draft can be deleted.")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_attachments SET document_id=NULL WHERE document_id=?`, doc.ID); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM approval_flow_documents WHERE id=?`, doc.ID)
			return err
		})
		if err != nil {
			return err
		}
		w.WriteHeader(204)
		return nil
	}
	if len(parts) == 1 && r.Method == http.MethodPatch {
		return s.changeDocument(w, r, v, doc, "update")
	}
	if len(parts) == 2 && r.Method == http.MethodPost {
		switch parts[1] {
		case "submit", "resubmit", "withdraw", "cancel", "terminate", "comment", "precheck", "executeAction":
			return s.changeDocument(w, r, v, doc, parts[1])
		}
	}
	return unavailable()
}

func (s *service) changeDocument(w http.ResponseWriter, r *http.Request, v viewer, initial document, action string) error {
	ctx := r.Context()
	body, err := body(w, r)
	if err != nil {
		return err
	}
	if action == "resubmit" || action == "comment" {
		if err := validateActionBody(action, body); err != nil {
			return err
		}
	}
	var request string
	if action != "update" && action != "precheck" {
		request, err = requestKey(body)
		if err != nil {
			return err
		}
	}
	if action == "terminate" {
		if !v.can(ctx, documentsResource, "manage") {
			return denied()
		}
	} else if !v.personal {
		return denied()
	}
	if action != "terminate" && action != "comment" && action != "precheck" && action != "executeAction" && initial.Applicant != v.id {
		if action == "resubmit" {
			return approvalError(apierror.PermissionDenied, "NOT_INITIATOR", "Only the applicant can resubmit.")
		}
		return denied()
	}
	if action == "executeAction" {
		return state("ACTION_NOT_ALLOWED", "No custom action with this name is installed.")
	}
	if action == "precheck" {
		return s.precheck(w, r, v, initial, body)
	}
	if def, err := documentVersion(ctx, s.db(), initial); err == nil {
		v, err = s.prepareApprovalData(ctx, v, def)
		if err != nil {
			return err
		}
	}
	legacyOperation := action + ":" + id(initial.ID) + ":" + v.id
	reviewRequired := false
	err = s.mutate(ctx, func(tx migration.Conn) error {
		if err := s.lockRow(ctx, tx, "approval_flow_documents", initial.ID); err != nil {
			return err
		}
		doc, err := findDocument(ctx, tx, initial.ID)
		if err != nil {
			return err
		}
		var current run
		if doc.Run.Valid {
			current, err = findRun(ctx, tx, doc.Run.Int64)
			if err != nil {
				return err
			}
		}
		var transitionInput object
		switch action {
		case "submit", "resubmit":
			payload := object{"values": asObject(body["values"])}
			if action == "submit" {
				payload["versionId"], payload["revision"] = body["versionId"], body["revision"]
			}
			binding := object{"digest": sha(jsonText(payload))}
			if action == "resubmit" && body["runId"] != nil {
				binding["runId"], binding["revision"] = body["runId"], body["revision"]
			}
			prior, err := lifecycleRequest(ctx, tx, doc, request, action, v.id)
			if err != nil {
				return err
			}
			if prior != nil {
				if prior["digest"] == nil {
					if action == "resubmit" {
						reviewRequired = true
						return nil
					}
					legacy, err := receipt(ctx, tx, 0, request, legacyOperation, sha(jsonText(body)))
					if err != nil {
						return err
					}
					if legacy == doc.ID {
						return nil
					}
					return reusedRequest()
				}
				for field, value := range binding {
					if jsonText(prior[field]) != jsonText(value) {
						return reusedRequest()
					}
				}
				return nil
			}
			transitionInput = binding
			if action == "resubmit" {
				bound := body["runId"] != nil
				if doc.Status != "returned" || !doc.Run.Valid {
					status, reason := apierror.FailedPrecondition, "INVALID_DOCUMENT_STATE"
					if bound {
						status, reason = apierror.Aborted, "DOCUMENT_CHANGED"
					}
					return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "approvalFlows", Message: "Only a returned document can be resubmitted.", Metadata: object{"status": doc.Status}})
				}
				if !bound && current.Seq != 1 || bound && (asString(body["runId"]) != id(current.ID) || asInt(body["revision"]) != current.Revision) {
					return conflict("DOCUMENT_CHANGED", "Refresh the returned document before resubmitting.")
				}
				if initial.Run != doc.Run || current.Status != "returned" {
					return conflict("DOCUMENT_CHANGED", "The document changed; refresh it.")
				}
				if prior, err := receipt(ctx, tx, current.ID, request, action, ""); err != nil {
					return err
				} else if prior != 0 {
					return reusedRequest()
				}
				transitionInput["runId"], transitionInput["revision"] = id(current.ID), current.Revision
			}
		case "withdraw", "cancel", "terminate":
			if current.ID != 0 {
				if prior, err := receipt(ctx, tx, current.ID, request, action, ""); err != nil || prior != 0 {
					return err
				}
			}
			if prior, err := lifecycleRequest(ctx, tx, doc, request, action, v.id); err != nil || prior != nil {
				return err
			}
		}
		switch action {
		case "submit", "resubmit", "update":
			if action == "submit" && doc.Status != "draft" || action == "update" && doc.Status != "draft" && doc.Status != "returned" {
				return state("INVALID_DOCUMENT_STATE", "The document cannot be changed in its current state.")
			}
			var def version
			var model workflow
			if doc.Status == "draft" {
				if action == "submit" {
					def, model, err = s.live(ctx, tx, doc.Key, v)
				} else {
					def, err = documentVersion(ctx, tx, doc)
					if err == nil {
						model, err = def.model()
					}
				}
			} else {
				def, err = findVersion(ctx, tx, "id=?", current.VersionID)
				if err == nil {
					model, err = def.model()
				}
			}
			if err != nil {
				return err
			}
			if action == "submit" && (asString(body["versionId"]) != id(def.ID) || body["revision"] == nil || asInt(body["revision"]) != def.Revision) {
				return conflict("DOCUMENT_CHANGED", "The approval definition changed. Refresh the form.")
			}
			original := doc.Values
			column := "start"
			if doc.Status == "returned" {
				column = "resubmit"
				if action != "update" {
					doc.Values = maps.Clone(original)
				}
			} else {
				doc.Values, _ = model.withoutRemoved(doc.Values)
				initDefaults(model.Fields, doc.Values, v.id, v.zone)
			}
			if err := s.applyForm(ctx, tx, v, model, doc.Values, asObject(body["values"]), column, action != "update"); err != nil {
				return err
			}
			if err := bindAttachments(ctx, tx, doc.ID, v.id, doc.Values); err != nil {
				return err
			}
			if action == "update" {
				if err := storeValues(ctx, tx, doc, model, v.locale); err != nil {
					return err
				}
				if current.ID != 0 {
					return increaseRevision(ctx, tx, current.ID)
				}
				return nil
			}
			if action == "resubmit" {
				if err := increaseRevision(ctx, tx, current.ID); err != nil {
					return err
				}
			}
			if err := s.beginRun(ctx, tx, v, &doc, def, model, action, request, current, original, transitionInput); err != nil {
				return err
			}
		case "withdraw":
			if doc.Status != "running" {
				return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "approvalFlows", Reason: "INVALID_DOCUMENT_STATE", Message: "Only a running document can be withdrawn.", Metadata: object{"status": doc.Status}})
			}
			def, err := findVersion(ctx, tx, "id=?", current.VersionID)
			if err != nil {
				return err
			}
			model, err := def.model()
			if err != nil {
				return err
			}
			rule, err := withdrawBlocker(ctx, tx, current, model)
			if err != nil {
				return err
			}
			if rule != "" {
				return apierror.New(apierror.Options{Status: apierror.FailedPrecondition, Domain: "approvalFlows", Reason: "WITHDRAW_NOT_ALLOWED", Message: "The document cannot be withdrawn.", Metadata: object{"rule": rule}})
			}
			if err := addEvent(ctx, tx, current.ID, current.Current.String, nil, v.id, false, action, nil); err != nil {
				return err
			}
			if err := increaseRevision(ctx, tx, current.ID); err != nil {
				return err
			}
			if err := s.finish(ctx, tx, &doc, current, def, model, v, action, "returned", request, "", false); err != nil {
				return err
			}
		case "cancel", "terminate":
			if doc.Status != "returned" && (action != "terminate" || doc.Status != "running") {
				return state("INVALID_DOCUMENT_STATE", "The document cannot be ended in its current state.")
			}
			status := "withdrawn"
			var details object
			if action == "terminate" {
				status = "terminated"
				reason := strings.TrimSpace(asString(body["reason"]))
				if reason == "" || len(reason) > 1000 {
					return invalid("COMMENT_REQUIRED", "A reason is required.")
				}
				details = object{"reason": reason}
			}
			if err := addEvent(ctx, tx, current.ID, current.Current.String, nil, v.id, false, action, details); err != nil {
				return err
			}
			def, err := findVersion(ctx, tx, "id=?", current.VersionID)
			if err != nil {
				return err
			}
			model, err := def.model()
			if err != nil {
				return err
			}
			if err := increaseRevision(ctx, tx, current.ID); err != nil {
				return err
			}
			if err := s.finish(ctx, tx, &doc, current, def, model, v, action, status, request, asString(details["reason"]), action == "terminate" && asBool(body["skipHooks"])); err != nil {
				return err
			}
		case "comment":
			if current.ID == 0 {
				return state("INVALID_DOCUMENT_STATE", "This document takes no comments.")
			}
			participant, err := documentParticipant(ctx, tx, v, doc)
			if err != nil {
				return err
			}
			if !participant {
				return approvalError(apierror.PermissionDenied, "PERMISSION_DENIED", "You cannot comment on this document.")
			}
			if prior, err := receipt(ctx, tx, current.ID, request, action, ""); err != nil || prior != 0 {
				return err
			}
			var legacy int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM approval_flow_requests WHERE run_id=0 AND request_id=? AND operation=?`, request, legacyOperation).Scan(&legacy); err != nil || legacy != 0 {
				return err
			}
			comment := taskComment(body)
			if comment == "" {
				return commentRequired("A comment is required.")
			}
			var taskID any
			if raw := asString(body["taskId"]); raw != "" {
				if !validID(raw) {
					return invalid("INVALID_ARGUMENT", "Invalid task identifier.")
				}
				t, err := scanTask(tx.QueryRowContext(ctx, taskSelect+`WHERE id=?`, raw))
				if errors.Is(err, sql.ErrNoRows) {
					return missing("TASK_NOT_FOUND", "The approval task does not exist.")
				}
				if err != nil {
					return err
				}
				if t.Assignee.String != v.id {
					return notAssignee()
				}
				if t.RunID != current.ID || t.Status != "pending" {
					return state("TASK_NOT_PENDING", "This task is not pending on this run.")
				}
				taskID = t.ID
			}
			if err := addEvent(ctx, tx, current.ID, current.Current.String, taskID, v.id, false, action, object{"comment": comment}); err != nil {
				return err
			}
		}
		if action == "submit" {
			return nil
		}
		return recordReceipt(ctx, tx, current.ID, doc.ID, request, action, "")
	})
	if err != nil {
		return err
	}
	s.dispatchNotices(ctx, initial.ID)
	if reviewRequired {
		view, err := s.documentView(ctx, s.db(), v, initial.ID)
		if err != nil {
			return err
		}
		view["reviewRequired"] = true
		return respond(w, 200, view)
	}
	return s.respondDocument(w, r, v, initial.ID, 200)
}

func (s *service) precheck(w http.ResponseWriter, r *http.Request, v viewer, initial document, input object) error {
	ctx := r.Context()
	event := asString(input["event"])
	switch event {
	case "start":
		if err := allowKeys(input, "event", "values"); err != nil {
			return err
		}
		if initial.Applicant != v.id {
			return approvalError(apierror.PermissionDenied, "NOT_PARTICIPANT", "Only the applicant can submit this document.")
		}
		if initial.Status != "draft" && initial.Status != "returned" {
			return state("INVALID_DOCUMENT_STATE", "Only drafts and returned documents can be submitted.")
		}
	case "act":
		if err := allowKeys(input, "event", "action", "values", "target", "comment", "taskId", "revision"); err != nil {
			return err
		}
		if value, ok := input["taskId"]; ok && !validID(asString(value)) {
			return invalid("INVALID_ARGUMENT", "Invalid task identifier.")
		}
		if value, ok := input["revision"]; ok && !validRevision(value) {
			return invalid("INVALID_ARGUMENT", "Invalid revision.")
		}
	case "extension":
		return state("ACTION_NOT_ALLOWED", "No custom action with this name is installed.")
	default:
		return invalid("INVALID_ARGUMENT", "Invalid precheck event.")
	}
	def, err := documentVersion(ctx, s.db(), initial)
	if err != nil {
		return err
	}
	v, err = s.prepareApprovalData(ctx, v, def)
	if err != nil {
		return err
	}
	var result hookResult
	rollback := errors.New("approval precheck complete")
	err = s.mutate(ctx, func(tx migration.Conn) error {
		if err := s.lockRow(ctx, tx, "approval_flow_documents", initial.ID); err != nil {
			return err
		}
		doc, err := findDocument(ctx, tx, initial.ID)
		if err != nil {
			return err
		}
		if doc.Status != initial.Status || doc.LifecycleVersion != initial.LifecycleVersion || !reflect.DeepEqual(doc.Values, initial.Values) {
			return conflict("DOCUMENT_CHANGED", "The document changed; refresh it.")
		}
		var current run
		if doc.Run.Valid {
			current, err = findRun(ctx, tx, doc.Run.Int64)
			if err != nil {
				return err
			}
		}
		var model workflow
		if doc.Status == "draft" && event == "start" {
			var live version
			live, model, err = s.live(ctx, tx, doc.Key, v)
			if err == nil && (live.ID != def.ID || live.Revision != def.Revision) {
				return conflict("DOCUMENT_CHANGED", "The document changed; refresh it.")
			}
		} else {
			model, err = def.model()
		}
		if err != nil {
			return err
		}
		column := "start"
		if event == "act" {
			where := `WHERE run_id=? AND assignee_id=? AND status='pending'`
			args := []any{current.ID, v.id}
			if taskID := asString(input["taskId"]); taskID != "" {
				where += ` AND id=?`
				args = append(args, taskID)
			}
			pending, err := tasks(ctx, tx, where+` LIMIT 2`, args...)
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				return approvalError(apierror.PermissionDenied, "NOT_ASSIGNEE", "No open task on this document belongs to you.")
			}
			if doc.Status != "running" {
				return state("INVALID_DOCUMENT_STATE", "The document is not running.")
			}
			if len(pending) > 1 {
				const message = "Select the task to precheck."
				return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Domain: "approvalFlows", Reason: "INVALID_ARGUMENT", Message: message, Metadata: object{"field": "taskId"}, FieldViolations: []apierror.FieldViolation{{Field: "taskId", Description: message}}})
			}
			if input["revision"] != nil && asInt(input["revision"]) != current.Revision {
				return conflict("DOCUMENT_CHANGED", "The document changed; refresh it.")
			}
			column = pending[0].Node
			action := asString(input["action"])
			if action == "done" {
				action = "complete"
			}
			result, err = s.interceptTask(ctx, tx, v, &doc, current, def, model, pending[0], action, input)
			if err != nil {
				return err
			}
		} else {
			action := "submit"
			if doc.Status == "returned" {
				column, action = "resubmit", "resubmit"
			} else {
				doc.Values, _ = model.withoutRemoved(doc.Values)
				initDefaults(model.Fields, doc.Values, v.id, v.zone)
			}
			if err := s.applyForm(ctx, tx, v, model, doc.Values, asObject(input["values"]), column, true); err != nil {
				return err
			}
			result, err = s.intercept(ctx, tx, &doc, def, model, hookInput{event: "beforeStart", column: column, action: action, actor: v, run: current, previous: initial.Values})
			if err != nil {
				return err
			}
		}
		access := model.access(nil, column)
		for field := range result.Set {
			if access[field] == "" {
				delete(result.Set, field)
			}
		}
		return rollback
	})
	if len(result.Rejection) > 0 {
		return respond(w, 200, object{"ok": false, "fieldViolations": result.violations(), "set": object{}})
	}
	if err != rollback {
		return err
	}
	return respond(w, 200, object{"ok": true, "fieldViolations": []object{}, "set": asObject(result.Set)})
}

func increaseRevision(ctx context.Context, db migration.Conn, runID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE approval_flow_runs SET revision=revision+1 WHERE id=?`, runID)
	return err
}

func withdrawBlocker(ctx context.Context, db migration.Conn, current run, m workflow) (string, error) {
	switch asString(m.Settings["withdraw"]) {
	case "never", "none":
		return "never", nil
	case "always", "beforeEnd":
		return "", nil
	}
	var acted bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_flow_events WHERE run_id=? AND action IN ('approve','reject','done','return','transfer'))`, current.ID).Scan(&acted)
	if acted {
		return "beforeFirstAction", nil
	}
	return "", err
}

func (s *service) taskRoute(w http.ResponseWriter, r *http.Request, v viewer, parts []string) error {
	if !v.personal {
		return denied()
	}
	if r.Method == http.MethodGet && len(parts) == 0 {
		if !s.standalone {
			return unavailable()
		}
		return s.listTasks(w, r, v)
	}
	if r.Method == http.MethodGet && len(parts) == 1 {
		if !s.standalone && (parts[0] == "counts" || parts[0] == "groups") {
			return unavailable()
		}
		if parts[0] == "counts" {
			return s.taskCounts(w, r, v)
		}
		if parts[0] == "groups" {
			return s.taskGroups(w, r, v)
		}
	}
	if r.Method != http.MethodPost || len(parts) != 2 || !validID(parts[0]) {
		return unavailable()
	}
	if !slices.Contains([]string{"approve", "reject", "complete", "return", "markRead"}, parts[1]) {
		return unavailable()
	}
	return s.decide(w, r, v, parts[0], parts[1])
}

func validateActionBody(action string, input object) error {
	var issues []apierror.InputIssue
	add := func(field, code, message string) {
		issues = append(issues, apierror.InputIssue{Path: []any{field}, Code: code, Message: message})
	}
	wrongType := func(field, expected string) {
		value, exists := input[field]
		typeName := "undefined"
		if exists {
			switch value.(type) {
			case nil:
				typeName = "null"
			case bool:
				typeName = "boolean"
			case json.Number:
				typeName = "number"
			case string:
				typeName = "string"
			case []any:
				typeName = "array"
			case object:
				typeName = "object"
			}
		}
		add(field, "invalid_type", "Invalid input: expected "+expected+", received "+typeName)
	}
	text := func(field string, min, max int, optional bool) {
		value, exists := input[field]
		if optional && !exists {
			return
		}
		s, ok := value.(string)
		if !ok {
			wrongType(field, "string")
			return
		}
		if field == "requestId" {
			s = strings.TrimSpace(s)
		}
		length := 0
		for _, r := range s {
			length += utf16.RuneLen(r)
		}
		if length < min {
			add(field, "too_small", "Too small: expected string to have >="+strconv.Itoa(min)+" characters")
		} else if length > max {
			add(field, "too_big", "Too big: expected string to have <="+strconv.Itoa(max)+" characters")
		}
	}
	text("requestId", 8, 128, false)
	_, hasRun := input["runId"]
	_, hasRevision := input["revision"]
	if action == "resubmit" {
		text("runId", 1, 64, true)
	}
	if action != "comment" && action != "markRead" && (action != "resubmit" || hasRevision) && !validRevision(input["revision"]) {
		if n, ok := input["revision"].(json.Number); !ok {
			wrongType("revision", "number")
		} else if strings.HasPrefix(n.String(), "-") {
			add("revision", "too_small", "Too small: expected number to be >=0")
		} else {
			wrongType("revision", "int")
		}
	}
	switch action {
	case "resubmit":
		if hasRun != hasRevision && len(issues) == 0 {
			issues = append(issues, apierror.InputIssue{Code: "custom", Message: "Send both runId and revision."})
		}
	case "comment":
		text("comment", 1, 1000, false)
		text("taskId", 1, 64, true)
	case "markRead":
		if value, exists := input["read"]; exists {
			if _, ok := value.(bool); !ok {
				wrongType("read", "boolean")
			}
		}
	case "return":
		text("comment", 1, 1000, false)
		text("target", 1, 64, false)
	default:
		text("comment", 0, 1000, true)
	}
	if len(issues) != 0 {
		return apierror.InvalidInput(issues)
	}
	return nil
}

func commentRequired(message string) error {
	return apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "COMMENT_REQUIRED", Domain: "approvalFlows", Message: message, Metadata: object{"field": "comment"}, FieldViolations: []apierror.FieldViolation{{Field: "comment", Description: message}}})
}

func taskComment(input object) string {
	comment := asString(input["comment"])
	if strings.TrimSpace(comment) == "" {
		return ""
	}
	return comment
}

func taskTarget(input object, action string) string {
	if action == "return" && input["target"] == nil {
		return "applicant"
	}
	return asString(input["target"])
}

func (s *service) interceptTask(ctx context.Context, tx migration.Conn, v viewer, doc *document, r run, def version, model workflow, t task, action string, input object) (hookResult, error) {
	step := model.Places[t.Node]
	if step == nil {
		return hookResult{}, state("ACTION_NOT_ALLOWED", "The task's workflow step no longer exists.")
	}
	allowed, needs := nodeActions(step)
	if !slices.Contains(allowed, action) {
		return hookResult{}, state("ACTION_NOT_ALLOWED", "This task does not allow that action.")
	}
	comment := taskComment(input)
	if needs[action] && comment == "" {
		return hookResult{}, commentRequired("A comment is required to " + action + ".")
	}
	target := taskTarget(input, action)
	if action == "return" {
		targets, err := returnTargets(ctx, tx, r.ID, step, model, v.locale)
		if err != nil {
			return hookResult{}, err
		}
		if !slices.ContainsFunc(targets, func(item object) bool { return item["target"] == target }) {
			keys := make([]string, len(targets))
			for i, item := range targets {
				keys[i] = asString(item["target"])
			}
			return hookResult{}, apierror.New(apierror.Options{Status: apierror.InvalidArgument, Reason: "INVALID_RETURN_TARGET", Domain: "approvalFlows", Message: `Cannot return to "` + target + `".`, Metadata: object{"targets": keys}})
		}
	}
	if r.OperationAt.IsZero() {
		r.OperationAt = now()
	}
	r.Revision++
	previous := maps.Clone(doc.Values)
	if err := s.applyForm(ctx, tx, v, model, doc.Values, asObject(input["values"]), step.Key, action == "approve" || action == "complete"); err != nil {
		return hookResult{}, err
	}
	if action == "complete" {
		action = "done"
	}
	return s.intercept(ctx, tx, doc, def, model, hookInput{event: "node." + t.Node + ".beforeAct", column: step.Key, action: action, actor: v, run: r, previous: previous, nodeRun: t.NodeRunID, task: t, comment: comment, target: target})
}

func checkTaskActor(t task, actorID, action string) error {
	if action == "markRead" && (t.Kind != "cc" || t.Status != "read" && t.Status != "unread") {
		return state("ACTION_NOT_ALLOWED", "Only a copy can be marked read or unread.")
	}
	if t.Assignee.String != actorID {
		return notAssignee()
	}
	return nil
}

func markCopy(ctx context.Context, tx migration.Conn, t task, actorID, key string, input object) error {
	const action = "markRead"
	read := input["read"] != false
	taskID := id(t.ID)
	operation, stored, err := requestReceipt(ctx, tx, t.RunID, key)
	if err != nil {
		return err
	}
	if operation != "" {
		switch operation {
		case action:
			// Original receipts from before unread support only carry a task ID.
			legacyRead := stored["actorId"] == nil && stored["read"] == nil && read
			if stored["taskId"] == taskID && (legacyRead || stored["actorId"] == actorID && stored["read"] == read) {
				return nil
			}
			if stored["digest"] == taskID+":"+actorID+":"+strconv.FormatBool(read) {
				return nil
			}
		case action + ":" + taskID + ":" + actorID:
			if stored["digest"] == sha(jsonText(input)) {
				return nil
			}
		default:
			return conflict("REQUEST_ID_REUSED", "The requestId was used for another operation.")
		}
		return reusedRequest()
	}
	status := "read"
	var acted any = now()
	if !read {
		status, acted = "unread", nil
	}
	if t.Status != status {
		if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_tasks SET status=?,updated_at=?,acted_at=? WHERE id=?`, status, now(), acted, t.ID); err != nil {
			return err
		}
		if err := addEvent(ctx, tx, t.RunID, t.Node, t.ID, actorID, false, status, nil); err != nil {
			return err
		}
	}
	return saveReceipt(ctx, tx, t.RunID, key, action, object{"taskId": taskID, "actorId": actorID, "read": read})
}

func (s *service) decide(w http.ResponseWriter, req *http.Request, v viewer, taskID, action string) error {
	ctx, db := req.Context(), s.db()
	input, err := body(w, req)
	if err != nil {
		return err
	}
	if err := validateActionBody(action, input); err != nil {
		return err
	}
	key := strings.TrimSpace(asString(input["requestId"]))
	initial, err := scanTask(db.QueryRowContext(ctx, taskSelect+`WHERE id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		if action == "markRead" {
			return apierror.New(apierror.Options{Status: apierror.NotFoundStatus, Reason: "TASK_NOT_FOUND", Domain: "approvalFlows", Message: "There is no task " + taskID + ".", Metadata: object{"taskId": taskID}})
		}
		return missing("TASK_NOT_FOUND", "The approval task does not exist.")
	}
	if err != nil {
		return err
	}
	if err := checkTaskActor(initial, v.id, action); err != nil {
		return err
	}
	current, err := findRun(ctx, db, initial.RunID)
	if err != nil {
		return err
	}
	if action != "markRead" {
		def, err := findVersion(ctx, db, "id=?", current.VersionID)
		if err != nil {
			return err
		}
		v, err = s.prepareApprovalData(ctx, v, def)
		if err != nil {
			return err
		}
	}
	legacy := action + ":" + id(initial.ID) + ":" + v.id
	err = s.mutate(ctx, func(tx migration.Conn) error {
		if err := s.lockRow(ctx, tx, "approval_flow_documents", current.DocumentID); err != nil {
			return err
		}
		t, err := scanTask(tx.QueryRowContext(ctx, taskSelect+`WHERE id=?`, taskID))
		if err != nil {
			return err
		}
		if err := checkTaskActor(t, v.id, action); err != nil {
			return err
		}
		if action == "markRead" {
			return markCopy(ctx, tx, t, v.id, key, input)
		}
		if prior, err := receipt(ctx, tx, current.ID, key, action, "", legacy); err != nil || prior != 0 {
			return err
		}
		r, err := findRun(ctx, tx, t.RunID)
		if err != nil {
			return err
		}
		doc, err := findDocument(ctx, tx, r.DocumentID)
		if err != nil {
			return err
		}
		if t.Status != "pending" || doc.Status != "running" || doc.Run.Int64 != r.ID {
			return state("TASK_NOT_PENDING", "This task no longer waits for your action.")
		}
		if r.Revision != asInt(input["revision"]) {
			return conflict("DOCUMENT_CHANGED", "The document changed. Refresh before deciding.")
		}
		def, err := findVersion(ctx, tx, "id=?", r.VersionID)
		if err != nil {
			return err
		}
		model, err := def.model()
		if err != nil {
			return err
		}
		r.OperationAt = now()
		if err := increaseRevision(ctx, tx, r.ID); err != nil {
			return err
		}
		if _, err := s.interceptTask(ctx, tx, v, &doc, r, def, model, t, action, input); err != nil {
			return err
		}
		r.Revision++
		step := model.Places[t.Node]
		comment, target := taskComment(input), taskTarget(input, action)
		if err := bindAttachments(ctx, tx, doc.ID, v.id, doc.Values); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_documents SET data=?,updated_at=? WHERE id=?`, jsonText(doc.Values), now(), doc.ID); err != nil {
			return err
		}
		status, event := action+"d", action
		if action == "reject" {
			status = "rejected"
		}
		if action == "complete" {
			status, event = "done", "done"
		}
		if action == "return" {
			status = "returned"
		}
		details := object{"comment": nullable(comment)}
		if action == "return" {
			details["target"] = target
		}
		if len(doc.Changes) != 0 {
			details["changes"] = doc.Changes
		}
		if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_tasks SET status=?,comment=?,acted_at=?,updated_at=? WHERE id=?`, status, nullable(comment), r.OperationAt, r.OperationAt, t.ID); err != nil {
			return err
		}
		if action == "return" {
			if _, err := tx.ExecContext(ctx, `UPDATE approval_flow_tasks SET status='cancelled',updated_at=? WHERE node_run_id=? AND status IN ('pending','waiting','unassigned')`, r.OperationAt, t.NodeRunID); err != nil {
				return err
			}
		}
		if err := addEvent(ctx, tx, r.ID, t.Node, t.ID, v.id, false, event, details); err != nil {
			return err
		}
		if _, err := s.runHook(ctx, tx, &doc, def, model, hookInput{event: "node." + t.Node + ".afterAct", action: event, actor: v, run: r, nodeRun: t.NodeRunID, task: t, comment: comment, target: target}); err != nil {
			return err
		}
		switch action {
		case "reject":
			if err := s.finish(ctx, tx, &doc, r, def, model, v, "reject", "rejected", "", comment, false); err != nil {
				return err
			}
		case "return":
			if err := s.finishNode(ctx, tx, &doc, r, def, model, v, t.Node, t.NodeRunID, "returned", target); err != nil {
				return err
			}
			if target == "applicant" {
				if err := s.finish(ctx, tx, &doc, r, def, model, v, "return", "returned", "", comment, false); err != nil {
					return err
				}
			} else if err := s.advance(ctx, tx, &doc, &r, model, def, v, "", target); err != nil {
				return err
			}
		default:
			outcome, err := s.settleWorkNode(ctx, tx, &doc, r, def, model, v, step, t.NodeRunID, false)
			if err != nil {
				return err
			}
			if outcome != "" {
				if err := s.advance(ctx, tx, &doc, &r, model, def, v, step.Key, ""); err != nil {
					return err
				}
			}
		}
		return recordReceipt(ctx, tx, r.ID, doc.ID, key, action, "")
	})
	if err != nil {
		return err
	}
	s.dispatchNotices(ctx, current.DocumentID)
	document, err := s.documentView(ctx, db, v, current.DocumentID)
	if err != nil {
		return err
	}
	acted, err := scanTask(db.QueryRowContext(ctx, taskSelect+`WHERE id=?`, taskID))
	if err != nil {
		return err
	}
	def, err := findVersion(ctx, db, "id=?", current.VersionID)
	if err != nil {
		return err
	}
	model, err := def.model()
	if err != nil {
		return err
	}
	view, err := s.taskView(ctx, db, v, model, acted, false)
	if err != nil {
		return err
	}
	var next any
	var nextTask, nextDoc int64
	err = db.QueryRowContext(ctx, `SELECT t.id,r.document_id FROM approval_flow_tasks t JOIN approval_flow_runs r ON r.id=t.run_id WHERE t.assignee_id=? AND t.status='pending' AND r.latest=true AND r.status='running' AND t.id<>? ORDER BY t.id LIMIT 1`, v.id, acted.ID).Scan(&nextTask, &nextDoc)
	if err == nil {
		next = object{"taskId": id(nextTask), "documentId": id(nextDoc)}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return respond(w, 200, object{"document": document, "task": view, "next": next})
}

func nodeActions(step *node) ([]string, map[string]bool) {
	if step == nil {
		return nil, nil
	}
	allowed := []string{}
	needs := map[string]bool{"return": true}
	if step.Type == "approve" {
		allowed = append(allowed, "approve")
		needs["approve"] = asBool(step.Actions["approveNeedsComment"])
		if step.Actions["reject"] != false {
			allowed = append(allowed, "reject")
			needs["reject"] = step.Actions["rejectNeedsComment"] != false
		}
	} else if step.Type == "handle" {
		allowed = append(allowed, "complete")
		needs["complete"] = asBool(step.Actions["doneNeedsComment"])
	}
	if len(allowed) > 0 && len(returnPolicies(step)) != 0 {
		allowed = append(allowed, "return")
	}
	return allowed, needs
}

func returnPolicies(step *node) []string {
	if step.Actions["return"] == nil {
		return []string{"applicant"}
	}
	return stringsOf(step.Actions["return"])
}

func returnTargets(ctx context.Context, db migration.Conn, runID int64, step *node, model workflow, locale string) ([]object, error) {
	out := []object{}
	policies := returnPolicies(step)
	if slices.Contains(policies, "applicant") {
		out = append(out, object{"target": "applicant", "name": "applicant"})
	}
	if slices.Contains(policies, "visited") || slices.Contains(policies, "previous") {
		keys, err := stringRows(ctx, db, `SELECT node_key FROM approval_flow_node_runs WHERE run_id=? AND node_key<>? AND status='completed' AND node_type IN ('approve','handle') ORDER BY id DESC`, runID, step.Key)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool)
		for _, key := range keys {
			if item := model.Places[key]; item != nil && !seen[key] {
				out = append(out, object{"target": key, "name": nodeName(model, key, locale)})
				seen[key] = true
				if !slices.Contains(policies, "visited") {
					break
				}
			}
		}
	}
	return out, nil
}
