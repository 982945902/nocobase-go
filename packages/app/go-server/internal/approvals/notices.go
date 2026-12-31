package approvals

import (
	"context"
	_ "embed"
	"encoding/json"
	"strings"

	"nocobase.local/server/internal/migration"
	"nocobase.local/server/internal/notification"
)

//go:embed notice-templates.json
var originalNoticeTemplates []byte

const noticeEffect = "approvalFlows:notify"

func NoticeKinds() []notification.Kind {
	var defaults map[string]map[string]map[string]map[string]string
	if err := json.Unmarshal(originalNoticeTemplates, &defaults); err != nil {
		panic(err)
	}
	label := func(key, value string) object {
		return object{"ns": PackageName, "key": key, "defaultValue": value}
	}
	type sampleVariable struct{ key, value string }
	groups := []struct {
		key, name string
		values    []sampleVariable
	}{
		{"document", "Approval", []sampleVariable{
			{"document.title", "Moving house"}, {"document.refKey", "L-123"}, {"document.status", ""},
			{"document.id", "123"}, {"document.url", "https://app.example.test/approvals/123"},
		}},
		{"approval", "Approval & node", []sampleVariable{
			{"approval.name", "Leave"}, {"approval.key", "leave"}, {"node.name", "Team lead"}, {"node.key", "review"},
		}},
		{"people", "People & action", []sampleVariable{
			{"applicant.nickname", "Alex"}, {"applicant.username", "alex"}, {"applicant.email", "alex@example.test"},
			{"actor.nickname", "Sam"}, {"actor.username", "sam"}, {"action.comment", "Reviewed"}, {"action.type", ""},
		}},
	}
	kinds := make([]notification.Kind, 0, len(defaults))
	for _, event := range []struct{ id, label, action string }{
		{"todo", "New task", "submit"}, {"cc", "Copy", "approve"}, {"approved", "Approved", "approve"},
		{"rejected", "Rejected", "reject"}, {"returned", "Returned for changes", "return"}, {"terminated", "Terminated", "terminate"},
	} {
		templates := defaults[event.id]
		if len(templates) == 0 {
			continue
		}
		recipients, status := "Applicant", event.id
		nodeEvent := event.id == "todo" || event.id == "cc"
		if nodeEvent {
			recipients, status = "Event recipients", "running"
		}
		variables := make([]map[string]any, 0, 16)
		sample := make(object, 16)
		for _, group := range groups {
			groupLabel := label("admin.notice.variableGroups."+group.key, group.name)
			for _, variable := range group.values {
				if !nodeEvent && strings.HasPrefix(variable.key, "node.") {
					continue
				}
				variables = append(variables, object{"name": variable.key, "group": groupLabel, "description": label("admin.notice.variables."+variable.key, variable.key)})
				sample[variable.key] = variable.value
			}
		}
		sample["document.status"], sample["action.type"] = status, event.action
		kinds = append(kinds, notification.Kind{
			ID: "approvalFlows." + event.id, Contributor: PackageName, CategoryKey: "approvalFlows",
			ContributorLabel:         label("noticeKinds.contributor", "Approvals"),
			Category:                 label("noticeKinds.category", "Approvals"),
			Name:                     label("admin.notice.events."+event.id, event.label),
			Trigger:                  label("admin.notice.triggers."+event.id, event.label),
			Recipients:               label("admin.notice.recipients."+event.id, recipients),
			BusinessRule:             label("noticeKinds.businessRule", "Sent through the channels selected by the approval administrator."),
			LanguagePolicy:           label("noticeKinds.languagePolicy", "Each recipient receives the notification in their preferred language."),
			Locales:                  []string{"en-US", "zh-CN", "zh-TW", "ja-JP", "de-DE", "es-ES", "fr-FR", "id-ID", "pt-BR", "vi-VN", "ko-KR", "ru-RU"},
			ConfiguredSenderChannels: true,
			Templates:                templates,
			Variables:                sample,
			VariableMetadata:         variables,
		})
	}
	return kinds
}

type approvalNotice struct {
	Event, Recipient, DocumentID, TaskID, RunID string
	Variables                                   object
}

func (s *service) queueNotice(ctx context.Context, db migration.Conn, doc document, r run, m workflow, event, node, recipient string, taskID int64) error {
	if s.notices == nil || recipient == "" {
		return nil
	}
	var active bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL)`, recipient).Scan(&active); err != nil {
		return err
	}
	if !active {
		return nil
	}
	locale := s.host.Config.DefaultLocale
	if locale == "" {
		locale = "en-US"
	}
	path := "/approvals/" + id(doc.ID)
	link := strings.TrimRight(s.host.Config.App.PublicOrigin, "/") + strings.TrimRight(s.host.Config.App.PublicBasePath, "/") + path
	columns := applicantColumns(m, doc.Status)
	if node != "" {
		columns = []string{node}
	}
	fields := m.access(columns, "")
	who, err := person(ctx, db, doc.Applicant)
	if err != nil {
		return err
	}
	title := nameForDocument(m, doc, who, visibleValues(doc.Values, fields), locale)
	variables := object{"locale": locale, "approval.name": m.card(doc.Key, locale)["name"], "document.title": title, "document.id": id(doc.ID), "document.url": link, "node.name": nodeName(m, node, locale)}
	item := approvalNotice{Event: event, Recipient: recipient, DocumentID: id(doc.ID), RunID: id(r.ID), Variables: variables}
	if taskID != 0 {
		item.TaskID = id(taskID)
	}
	var transitionID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM approval_flow_transitions WHERE lifecycle=? AND record_id=? ORDER BY id DESC LIMIT 1`, lifecycleName, id(doc.ID)).Scan(&transitionID); err != nil {
		return err
	}
	at := now()
	_, err = db.ExecContext(ctx, `INSERT INTO approval_flow_effect_runs (transition_id,lifecycle,record_id,effect,stay_bound,status,max_attempts,payload,created_at,updated_at,run_after) VALUES (?,?,?,?,false,'queued',5,?,?,?,?)`, transitionID, lifecycleName, id(doc.ID), noticeEffect, jsonText(item), at, at, at)
	return err
}

func (s *service) deliverNotice(ctx context.Context, item approvalNotice) error {
	var active bool
	if err := s.db().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM "user" WHERE id=? AND kind='person' AND disabled_at IS NULL AND deleted_at IS NULL)`, item.Recipient).Scan(&active); err != nil || !active {
		return err
	}
	path := "/approvals/" + item.DocumentID
	_, err := s.notices.Notify(ctx, item.Recipient, notification.Dispatch{
		Kind: "approvalFlows." + item.Event, SourceType: "approvalFlows.document", SourceID: item.DocumentID, SourcePath: path,
		IdempotencyKey: "approvalFlows:" + sha(item.Event+"\x00"+item.RunID+"\x00"+item.TaskID+"\x00"+item.Recipient),
		Message:        object{"category": "approvals", "target": object{"type": "route", "path": path}}, Context: item.Variables,
	})
	return err
}

