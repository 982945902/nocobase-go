package chat

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/models"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/database"
)

const conversationColumns = `"id","user_id","agent_id","mode","model_service","model","fallback_from_agent_id","title","title_source","category","source","read","thread","last_seq","last_message_at","archived_at","locked_at","created_at","updated_at","metadata","show_in_chat_list","runner_id","seen_seq","needs_you","needs_you_seq","needs_you_text","project_id"`

type conversation struct {
	id, owner, agent, mode, titleSource, category, source                         string
	lastAt, createdAt, updatedAt, archived, locked                                database.UTCDateTime
	provider, model, fallback, title, metadata, runner, needs, needsText, project sql.NullString
	read, visible                                                                 bool
	thread, lastSeq, seen                                                         int
	needsSeq                                                                      sql.NullInt64
}
type snapshot struct {
	cutoff      int
	at, updated database.UTCDateTime
	title       sql.NullString
}
type scanner interface{ Scan(...any) error }

func readConversation(row scanner) (c conversation, err error) {
	err = row.Scan(&c.id, &c.owner, &c.agent, &c.mode, &c.provider, &c.model, &c.fallback, &c.title, &c.titleSource, &c.category, &c.source, &c.read, &c.thread, &c.lastSeq, &c.lastAt, &c.archived, &c.locked, &c.createdAt, &c.updatedAt, &c.metadata, &c.visible, &c.runner, &c.seen, &c.needs, &c.needsSeq, &c.needsText, &c.project)
	return
}
func findConversation(ctx context.Context, q databaseQuery, id string) (conversation, error) {
	c, err := readConversation(q.QueryRowContext(ctx, "SELECT "+conversationColumns+` FROM "ag_conversations" WHERE "id"=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Conversation")
	}
	return c, err
}
func owned(ctx context.Context, q databaseQuery, id, owner string) (conversation, error) {
	c, err := findConversation(ctx, q, id)
	if err == nil && c.owner != owner {
		err = missing("Conversation")
	}
	return c, err
}
func lockOwned(ctx context.Context, tx *sql.Tx, id, owner string) (conversation, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "id"="id" WHERE "id"=? AND "user_id"=?`, id, owner); err != nil {
		return conversation{}, err
	}
	return owned(ctx, tx, id, owner)
}
func accessible(ctx context.Context, q databaseQuery, id, user string) (conversation, *snapshot, error) {
	c, err := findConversation(ctx, q, id)
	if err != nil || c.owner == user {
		return c, nil, err
	}
	share := new(snapshot)
	err = q.QueryRowContext(ctx, `SELECT "cutoff_seq","snapshot_at","updated_at","title" FROM "ag_conversation_shares" WHERE "conversation_id"=? AND "user_id"=?`, id, user).Scan(&share.cutoff, &share.at, &share.updated, &share.title)
	if errors.Is(err, sql.ErrNoRows) {
		err = missing("Conversation")
	}
	return c, share, err
}
func nullable(s sql.NullString) any {
	if !s.Valid {
		return nil
	}
	return s.String
}
func agentRef(id string, agent object) object {
	archived := agent["archivedAt"] != nil || agent["status"] == "archived" || agent["status"] == "disabled"
	return object{"id": id, "name": agent["name"], "nameText": agent["nameText"], "avatar": agent["avatar"], "archived": archived}
}
func (s *service) view(ctx context.Context, c conversation, share *snapshot, detail bool) (object, error) {
	id := c.agent
	if c.mode == "online" {
		id = "online"
		if c.provider.Valid && c.model.Valid {
			id = roster.ChatAgentID(c.provider.String, c.model.String)
		}
	}
	var agent object
	var err error
	if c.mode == "online" && c.provider.Valid && c.model.Valid {
		agent, err = s.modelAgent(ctx, c.provider.String, c.model.String)
	} else {
		agent, err = roster.Get(ctx, s.h.DB, id)
	}
	if err != nil {
		return nil, err
	}
	ref := agentRef(id, agent)
	if c.mode == "online" && agent == nil && c.model.Valid {
		var title string
		var modelsJSON sql.NullString
		err = s.h.DB.QueryRowContext(ctx, `SELECT "title","models" FROM "ag_model_services" WHERE "name"=?`, c.provider.String).Scan(&title, &modelsJSON)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		label := c.model.String
		var definitions []object
		if json.Unmarshal([]byte(modelsJSON.String), &definitions) == nil {
			for _, definition := range definitions {
				if definition["value"] == c.model.String && text(definition["label"]) != "" {
					label = text(definition["label"])
					break
				}
			}
		}
		if title != "" {
			label = title + " · " + label
		}
		ref["name"] = label
	}
	result := object{"id": c.id, "title": nullable(c.title), "titleSource": c.titleSource, "category": c.category, "source": c.source, "mode": c.mode, "agent": ref, "fallbackFrom": nil, "showInChatList": c.visible, "read": c.read, "lastMessageAt": c.lastAt, "archivedAt": null(string(c.archived)), "createdAt": c.createdAt, "updatedAt": c.updatedAt, "lastSeq": c.lastSeq, "run": nil}
	if share != nil {
		if c.mode != "online" {
			ref["avatar"] = nil
			ref["archived"] = false
		}
		result["title"], result["titleSource"], result["category"], result["source"] = nullable(share.title), "user", "chat", "panel"
		result["showInChatList"], result["read"], result["lastMessageAt"], result["archivedAt"] = false, true, share.at, nil
		result["updatedAt"], result["lastSeq"], result["links"] = share.updated, share.cutoff, []object{}
		result["availability"] = object{"online": false, "reason": nil, "onlineRunners": 0}
		result["canFallback"], result["canRestore"] = false, false
		result["snapshot"] = object{"cutoffSeq": share.cutoff, "snapshotAt": share.at}
		return result, nil
	}
	result["seenSeq"], result["projectId"] = c.seen, nullable(c.project)
	if c.needs.Valid && c.needsSeq.Valid {
		result["needsYou"] = object{"reason": c.needs.String, "seq": c.needsSeq.Int64, "text": nullable(c.needsText)}
	}
	if c.fallback.Valid {
		fallback, err := roster.Get(ctx, s.h.DB, c.fallback.String)
		if err != nil {
			return nil, err
		}
		result["fallbackFrom"] = agentRef(c.fallback.String, fallback)
	}
	if c.runner.Valid {
		var name, status string
		err := s.h.DB.QueryRowContext(ctx, `SELECT "name","status" FROM "ag_runners" WHERE "id"=?`, c.runner.String).Scan(&name, &status)
		if errors.Is(err, sql.ErrNoRows) {
			status = "missing"
		} else if err != nil {
			return nil, err
		}
		result["runner"] = object{"id": c.runner.String, "name": null(name), "status": status}
	}
	links, err := s.links(ctx, c)
	if err != nil {
		return nil, err
	}
	result["links"] = links
	var runID string
	if c.mode == "runner" {
		id, status, accept, err := openRun(ctx, s.h.DB, c.id)
		if err != nil {
			return nil, err
		}
		if id != "" {
			runID = id
			result["run"] = object{"id": id, "status": status, "acceptsInput": accept}
		}
	}
	meta := jsonObject(c.metadata)
	call := obj(obj(meta["onlineAgent"])["call"])
	if c.mode == "online" || meta["runnerOnlineAgent"] != nil {
		execution := object{"status": "idle"}
		if runID != "" || call["state"] == "running" && s.current(c.id) != nil {
			execution["status"] = "running"
		}
		if call["state"] == "running" && s.current(c.id) == nil {
			execution["interrupted"] = true
		}
		if call["state"] == "waitingApproval" {
			execution["waitingApproval"] = true
		}
		for _, key := range []string{"messageId", "revision", "outcome", "requiresEffectReview"} {
			if v := call[key]; v != nil {
				execution[key] = v
			}
		}
		result["execution"] = execution
	}
	if detail {
		reason := any(nil)
		online := true
		count := 0
		if c.mode == "runner" {
			options, err := s.runnerChoices(ctx, c, agent)
			if err != nil {
				return nil, err
			}
			for _, option := range options {
				if option["status"] == "online" && (c.runner.String == "" || c.runner.String == option["id"]) {
					count++
				}
			}
			online = count > 0
			switch {
			case agent == nil:
				reason = "agentMissing"
			case ref["archived"] == true:
				reason = "agentArchived"
			case !roster.MayInvoke(agent, c.owner):
				reason = "forbidden"
			case !online:
				reason = "noRunner"
			}
			if reason != nil {
				online = false
			}
			result["effort"] = meta["effort"]
		}
		result["availability"] = object{"online": online, "reason": reason, "onlineRunners": count}
		result["canFallback"], result["canRestore"] = false, false
	}
	return result, nil
}
func openRun(ctx context.Context, q databaseQuery, id string) (runID, status string, accept bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT "id","status","accepts_input" FROM "ag_runs" WHERE "subject_kind"='conversation' AND "subject_id"=? AND "status" IN ('queued','dispatched','running') ORDER BY CASE "status" WHEN 'running' THEN 0 WHEN 'dispatched' THEN 1 ELSE 2 END,"created_at" DESC,"id" DESC`, id).Scan(&runID, &status, &accept)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}
func (s *service) get(w http.ResponseWriter, r *http.Request, a actor) error {
	if a.runID != "" && a.runConversation != queryID(r) {
		return missing("Conversation")
	}
	c, share, err := accessible(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	if a.runID != "" && share != nil {
		return missing("Conversation")
	}
	v, err := s.view(r.Context(), c, share, true)
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func pageSize(r *http.Request, fallback, max int) (int, error) {
	v := r.URL.Query().Get("pageSize")
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		return 0, invalid("Invalid pageSize.")
	}
	return n, nil
}
func (s *service) list(w http.ResponseWriter, r *http.Request, a actor) error {
	q := r.URL.Query()
	limit, err := pageSize(r, 30, 100)
	if err != nil {
		return err
	}
	where := []string{`"user_id"=?`, `"show_in_chat_list"=TRUE`}
	args := []any{a.id}
	switch q.Get("archived") {
	case "true":
		where = append(where, `"archived_at" IS NOT NULL`)
	case "", "false":
		where = append(where, `"archived_at" IS NULL`)
	case "all":
	default:
		return invalid("Invalid archived value.")
	}
	if mode := q.Get("mode"); mode != "" {
		if mode != "online" && mode != "runner" {
			return invalid("Invalid mode.")
		}
		where = append(where, `"mode"=?`)
		args = append(args, mode)
	}
	if source := q.Get("source"); source != "" {
		where = append(where, `"source"=?`)
		args = append(args, source)
	}
	if id := q.Get("agentId"); id != "" {
		if id == "online" {
			where = append(where, `"mode"='online'`)
		} else {
			agent, err := roster.Get(r.Context(), s.h.DB, id)
			if err != nil {
				return err
			}
			chat := obj(agent["chat"])
			if chat != nil {
				where = append(where, `"mode"='online' AND "model_service"=? AND "model"=?`)
				args = append(args, chat["modelService"], chat["model"])
			} else {
				where = append(where, `"agent_id"=?`)
				args = append(args, id)
			}
		}
	}
	if kind, target := q.Get("linkKind"), q.Get("linkTargetId"); kind != "" || target != "" {
		if !kindPattern.MatchString(kind) || target == "" || !length(target, 255) {
			return invalid("linkKind and linkTargetId go together.")
		}
		where = append(where, `EXISTS (SELECT 1 FROM "ag_conversation_links" l WHERE l."conversation_id"="ag_conversations"."id" AND l."kind"=? AND l."target_id"=?)`)
		args = append(args, kind, target)
	}
	if search := strings.TrimSpace(q.Get("q")); search != "" {
		search = strings.ToLower(strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(search))
		where = append(where, `(LOWER("title") LIKE ? ESCAPE '!' OR EXISTS (SELECT 1 FROM "ag_conversation_messages" m WHERE m."conversation_id"="ag_conversations"."id" AND LOWER(m."search_text") LIKE ? ESCAPE '!'))`)
		args = append(args, "%"+search+"%", "%"+search+"%")
	}
	if token := q.Get("pageToken"); token != "" {
		b, err := base64.RawURLEncoding.DecodeString(token)
		var cursor []string
		if err != nil || json.Unmarshal(b, &cursor) != nil || len(cursor) != 2 {
			return invalid("pageToken is not one this API gave.")
		}
		where = append(where, `("last_message_at"<? OR ("last_message_at"=? AND "id"<?))`)
		at := database.UTCDateTime(cursor[0])
		if database.IsMySQL(s.h.DB) {
			if err := at.Scan(cursor[0]); err != nil {
				return invalid("pageToken is not one this API gave.")
			}
		}
		args = append(args, at, at, cursor[1])
	}
	args = append(args, limit+1)
	rows, err := s.h.DB.QueryContext(r.Context(), "SELECT "+conversationColumns+` FROM "ag_conversations" WHERE `+strings.Join(where, " AND ")+` ORDER BY "last_message_at" DESC,"id" DESC`+pageLimit(s.h.DB, "?"), args...)
	if err != nil {
		return err
	}
	var records []conversation
	for rows.Next() {
		c, err := readConversation(rows)
		if err != nil {
			rows.Close()
			return err
		}
		records = append(records, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	meta := object{}
	if len(records) > limit {
		records = records[:limit]
		c := records[limit-1]
		meta["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(encode([]string{string(c.lastAt), c.id})))
	}
	result := make([]object, 0, len(records))
	for _, c := range records {
		v, err := s.view(r.Context(), c, nil, false)
		if err != nil {
			return err
		}
		result = append(result, v)
	}
	return response(w, 200, result, meta)
}

type selectedModel struct {
	Provider string `json:"modelService"`
	Model    string `json:"model"`
}
type createInput struct {
	Agent   string         `json:"agentId"`
	Title   string         `json:"title"`
	Source  string         `json:"source"`
	Project *string        `json:"projectId"`
	Effort  *string        `json:"effort"`
	Visible *bool          `json:"showInChatList"`
	Model   *selectedModel `json:"selectedModel"`
	Config  object         `json:"config"`
}

func (s *service) checkedAgent(ctx context.Context, a actor, id string) (object, error) {
	if id == "" || id == "online" {
		return nil, nil
	}
	agent, err := roster.Get(ctx, s.h.DB, id)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, failure(apierror.NotFoundStatus, "AGENT_NOT_FOUND", "Agent not found.")
	}
	if !roster.MayChat(agent, a.perms) {
		return nil, denied("You cannot chat with this agent.")
	}
	if agent["archivedAt"] != nil || agent["status"] == "archived" {
		return nil, conflict("The agent is archived.")
	}
	if agent["source"] != "service" && !roster.MayInvoke(agent, a.id) {
		return nil, denied("You cannot invoke this agent.")
	}
	return agent, nil
}
func (s *service) create(w http.ResponseWriter, r *http.Request, a actor) error {
	var in createInput
	if err := body(w, r, &in); err != nil {
		return err
	}
	ctx := r.Context()
	if err := validateConfig(in.Config, false); err != nil {
		return err
	}
	delete(in.Config, "context")
	in.Title = cleanTitle(in.Title)
	if !length(in.Title, 200) {
		return invalid("The conversation title is too long.")
	}
	if in.Source == "" {
		in.Source = "panel"
	}
	if in.Source != "panel" && !s.hasSource(in.Source) {
		return invalid("Unknown conversation source.")
	}
	prefs, err := s.readPreferences(ctx, a.id)
	if err != nil {
		return err
	}
	id := in.Agent
	if id == "" {
		id = text(in.Config["agentId"])
	}
	if id == "" {
		id = text(prefs["defaultAgentId"])
		if id == "" {
			setting, err := s.setting(ctx, "chat")
			if err != nil {
				return err
			}
			id = text(setting["defaultAgentId"])
		}
	}
	if !length(id, 64) {
		return invalid("Invalid agentId.")
	}
	if s.options.Demo.Enabled() && in.Agent == "" && text(in.Config["agentId"]) == "" {
		id = "online"
	}
	agent, err := s.checkedAgent(ctx, a, id)
	if err != nil {
		return err
	}
	mode := "runner"
	var model selectedModel
	meta := object{}
	if in.Config == nil {
		in.Config = object{}
	}
	if render := s.h.KnowledgePrompt; render != nil {
		prompt, err := render(ctx, "")
		if err != nil {
			return err
		}
		in.Config["systemPrompt"] = prompt
	}
	if id == "" || id == "online" || agent["source"] == "service" {
		if in.Project != nil {
			return invalid("Only Runner conversations can select a project.")
		}
		if in.Effort != nil {
			return invalid("Chat Agents do not support conversation reasoning effort.")
		}
		mode, id = "online", "0"
		if in.Model != nil {
			model = *in.Model
			if model.Provider == "" || model.Model == "" {
				return invalid("Invalid selectedModel.")
			}
		}
		if chat := obj(agent["chat"]); chat != nil {
			direct := selectedModel{text(chat["modelService"]), text(chat["model"])}
			if in.Model != nil && model != direct {
				return invalid("The selected model conflicts with this Chat Agent.")
			}
			model = direct
		}
		if in.Source == "panel" || agent["source"] == "service" {
			var ref *models.ModelRef
			if model.Provider != "" {
				ref = &models.ModelRef{ModelService: model.Provider, Model: model.Model}
			}
			choice, err := models.SelectPanel(ctx, s.h, a.perms, nil, ref)
			if err != nil {
				return err
			}
			model = selectedModel{choice.ProviderID, choice.ModelID}
			if _, exists := in.Config["scope"]; !exists {
				in.Config["scope"] = []string{"agents.chatAgent"}
			}
			applyModelDefaults(in.Config, choice, in.Config, false)
		} else {
			selected, err := models.Select(ctx, s.h, a.id, model.Provider, model.Model)
			if err != nil {
				return err
			}
			model = selectedModel{selected.ProviderID, selected.ModelID}
		}
		if err := s.snapshotOnlineTools(ctx, in.Config); err != nil {
			return err
		}
		meta["onlineAgent"] = object{"version": 1, "config": in.Config}
	} else {
		if s.options.Demo.Enabled() {
			return runnerUnavailableInDemo()
		}
		if in.Model != nil {
			return invalid("Only Chat Agents can select a model.")
		}
		if in.Project != nil {
			return invalid("Project is unavailable.")
		}
		choices, err := s.runnerChoices(ctx, conversation{mode: "runner", owner: a.id}, agent)
		if err != nil {
			return err
		}
		if len(choices) == 0 {
			return conflict("This agent has no available execution environment.")
		}
		if in.Effort != nil {
			if !supportsEffort(agent, *in.Effort) {
				return invalid("The reasoning effort is not supported by this agent.")
			}
			meta["effort"] = *in.Effort
		} else if effort := text(prefs["effort"]); supportsEffort(agent, effort) {
			meta["effort"] = effort
		}
		meta["runnerOnlineAgent"] = object{"version": 1, "config": in.Config}
	}
	titleSource := "auto"
	if in.Title != "" {
		titleSource = "user"
	}
	at := now()
	cid, err := nextID(s.h)
	if err != nil {
		return err
	}
	visible := in.Visible == nil || *in.Visible
	_, err = s.h.DB.ExecContext(ctx, `INSERT INTO "ag_conversations" ("id","user_id","agent_id","mode","model_service","model","title","title_source","category","source","show_in_chat_list","metadata","last_message_at","created_at","updated_at") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, cid, a.id, id, mode, null(model.Provider), null(model.Model), null(in.Title), titleSource, "chat", in.Source, visible, encode(meta), at, at, at)
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, cid, nil)
	c, err := owned(ctx, s.h.DB, cid, a.id)
	if err != nil {
		return err
	}
	v, err := s.view(ctx, c, nil, true)
	if err != nil {
		return err
	}
	return response(w, 201, v)
}
func (s *service) update(w http.ResponseWriter, r *http.Request, a actor) error {
	var in object
	if err := body(w, r, &in); err != nil {
		return err
	}
	var title string
	var archived bool
	hasTitle, err := optional(in, "title", &title)
	if err != nil {
		return err
	}
	hasArchived, err := optional(in, "archived", &archived)
	if err != nil {
		return err
	}
	for key := range in {
		if key != "title" && key != "archived" && key != "projectId" {
			return invalid("Unknown field " + key + ".")
		}
	}
	if !length(title, 400) {
		return invalid("The conversation title is too long.")
	}
	title = cleanTitle(title)
	if chars := []rune(title); len(chars) > 200 {
		title = string(chars[:200])
	}
	ctx := r.Context()
	id := queryID(r)
	c, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		var sets []string
		var args []any
		if v, ok := in["projectId"]; ok && v != nullable(c.project) {
			if c.mode != "runner" {
				return c, invalid("Only Runner conversations can select a project.")
			}
			var hasUser bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM "ag_conversation_messages" WHERE "conversation_id"=? AND "role"='user')`, id).Scan(&hasUser); err != nil {
				return c, err
			}
			if hasUser {
				return c, conflict("Start a new conversation to choose another project.")
			}
			if v != nil {
				return c, invalid("Project is unavailable.")
			}
			sets = append(sets, "project_id=NULL")
		}
		if hasTitle {
			sets = append(sets, `"title"=?`, `"title_source"='user'`)
			args = append(args, null(title))
		}
		if hasArchived {
			if archived {
				sets = append(sets, "archived_at=COALESCE(archived_at,?)", "needs_you=NULL", "needs_you_seq=NULL", "needs_you_text=NULL", "noticed_seq=NULL")
				args = append(args, now())
			} else {
				sets = append(sets, "archived_at=NULL")
			}
		}
		if len(sets) == 0 {
			return c, nil
		}
		sets = append(sets, `"updated_at"=?`)
		args = append(args, now(), id)
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_conversations" SET `+strings.Join(sets, ",")+` WHERE "id"=?`, args...); err != nil {
			return c, err
		}
		return owned(ctx, tx, id, a.id)
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, nil)
	v, err := s.view(ctx, c, nil, true)
	if err != nil {
		return err
	}
	return response(w, 200, v)
}

func (s *service) markRead(w http.ResponseWriter, r *http.Request, a actor) error {
	c, err := owned(r.Context(), s.h.DB, queryID(r), a.id)
	if err != nil {
		return err
	}
	return s.acknowledge(w, r, a, c.lastSeq)
}
func (s *service) markSeen(w http.ResponseWriter, r *http.Request, a actor) error {
	var in struct {
		Seq *int `json:"seq"`
	}
	if err := body(w, r, &in); err != nil {
		return err
	}
	if in.Seq == nil || *in.Seq < 0 {
		return invalid("seq must be a message seq.")
	}
	return s.acknowledge(w, r, a, *in.Seq)
}
func (s *service) acknowledge(w http.ResponseWriter, r *http.Request, a actor, through int) error {
	ctx := r.Context()
	id := queryID(r)
	c, err := transact(ctx, s.h.DB, func(tx *sql.Tx) (conversation, error) {
		c, err := lockOwned(ctx, tx, id, a.id)
		if err != nil {
			return c, err
		}
		seen := max(c.seen, min(through, c.lastSeq))
		settle := c.needs.Valid && c.needs.String != "confirm" && seen >= int(c.needsSeq.Int64)
		if seen == c.seen && (c.read || seen < c.lastSeq) && !settle {
			return c, nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE "ag_conversations" SET "seen_seq"=?,"read"=?,"needs_you"=CASE WHEN ?=TRUE THEN NULL ELSE "needs_you" END,"needs_you_seq"=CASE WHEN ?=TRUE THEN NULL ELSE "needs_you_seq" END,"needs_you_text"=CASE WHEN ?=TRUE THEN NULL ELSE "needs_you_text" END,"noticed_seq"=CASE WHEN ?=TRUE THEN NULL ELSE "noticed_seq" END WHERE "id"=?`, seen, c.read || seen >= c.lastSeq, settle, settle, settle, settle, id)
		if err != nil {
			return c, err
		}
		return owned(ctx, tx, id, a.id)
	})
	if err != nil {
		return err
	}
	s.changed(ctx, a.id, id, object{"seenSeq": c.seen})
	v, err := s.view(ctx, c, nil, true)
	if err != nil {
		return err
	}
	return response(w, 200, v)
}
func (s *service) attention(w http.ResponseWriter, r *http.Request, a actor) error {
	var unread, needs int
	err := s.h.DB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(CASE WHEN "read"=FALSE THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN LENGTH("needs_you")>0 THEN 1 ELSE 0 END),0) FROM "ag_conversations" WHERE "user_id"=? AND "show_in_chat_list"=TRUE AND "archived_at" IS NULL`, a.id).Scan(&unread, &needs)
	if err != nil {
		return err
	}
	return response(w, 200, object{"unread": unread, "needsYou": needs})
}
