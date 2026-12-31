package roster

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
)

type routeHandler func(http.ResponseWriter, *http.Request, *authorization.Permissions) error
type routes struct{ h *host.Host }

// Register mounts definition management, discovery, and directory reads.
func Register(mux *http.ServeMux, h *host.Host) error {
	s := routes{h: h}
	mount := func(pattern, permission string, scoped bool, handler routeHandler) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			resolve := h.Person
			if scoped {
				resolve = h.Permissions
			}
			p, err := resolve(r)
			if err != nil {
				return err
			}
			if permission != "" {
				resource, action, _ := strings.Cut(permission, "/")
				if !p.Can(r.Context(), authorization.ActionAccess(resource, action)) {
					return forbid("This needs " + resource + " " + action + " permission.")
				}
			}
			if id := r.PathValue("agentId"); r.Pattern != "" && strings.Contains(pattern, "{agentId}") && (len(id) == 0 || len(id) > 64) {
				return input("agentId", "Invalid agent identifier")
			}
			return handler(w, r, p)
		}))
	}
	const read = "agents.agents/read"
	const manage = "agents.agents/manage"
	mount("GET /api/agents", "", false, s.chatDirectory)
	mount("GET /api/agents/{agentId}", "", false, s.chatDirectory)
	mount("PATCH /api/agents/{agentId}", manage, true, s.patch)
	mount("DELETE /api/agents/{agentId}", manage, true, s.remove)
	mount("GET /api/agents/{agentId}/history", read, true, s.history)
	mount("GET /api/agents/{agentId}/reach", read, true, s.reach)
	mount("GET /api/agents/{agentId}/previewBrief", read, true, s.preview)
	mount("GET /api/agents/available", "", true, s.available)
	mount("GET /api/agents/chatAgents", "", false, s.chatCards)
	mount("POST /api/agents/chatAgents", manage, true, s.createChat)
	mount("GET /api/agents/chatRoles", read, true, s.roles)
	mount("GET /api/agents/actions", read, true, s.actions)
	mount("GET /api/agents/users", read, true, s.users)
	mount("GET /api/agents/vocabulary", "", false, s.vocabulary)
	mount("POST /api/agents/runnerAgents", manage, true, s.createCoding)
	mount("GET /api/settings/agents", read, true, s.settings)
	mount("GET /api/settings/agents/{agentId}", read, true, s.settings)
	mount("GET /api/settings/agents/runAgents", read, true, s.runDirectory)
	mount("GET /api/settings/agents/agentNames", "agents.prices/read", true, s.runDirectory)
	mount("GET /api/me/agents/runAgents", "", false, s.runDirectory)
	mount("GET /api/me/agents/agentNames", "", false, s.runDirectory)
	return nil
}

func forbid(message string) error {
	return problem(apierror.PermissionDenied, "FORBIDDEN", message, nil)
}
func render(w http.ResponseWriter, status int, data any, meta map[string]any) error {
	body := map[string]any{"data": data}
	if meta != nil {
		body["meta"] = meta
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}
func listResponse(w http.ResponseWriter, rows []map[string]any) error {
	return render(w, http.StatusOK, rows, map[string]any{"total": len(rows)})
}

func decodeBody(r *http.Request, to any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(to); err != nil {
		return input("body", err.Error())
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return input("body", "Expected one JSON value")
	}
	return nil
}

func (s routes) createCoding(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var in runnerInput
	if err := decodeBody(r, &in); err != nil {
		return err
	}
	if in.Tool == nil || toolNames[*in.Tool] == "" {
		return input("tool", "Invalid coding tool")
	}
	if in.Model == nil || len([]rune(*in.Model)) > 200 {
		return input("model", "Invalid model")
	}
	if in.DisplayModel != nil && (len(*in.DisplayModel) == 0 || len([]rune(*in.DisplayModel)) > 200) {
		return input("displayModel", "Invalid model title")
	}
	if in.Description != nil && len([]rune(*in.Description)) > 10000 {
		return input("description", "Text is too long")
	}
	if err := validateScope(in.ActionScope); err != nil {
		return err
	}
	if err := s.validateActions(in.Actions); err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	agent, err := createRunner(ctx, s.h, tx, in, p.Principal().ID)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.h.Work.Notify()
	return render(w, http.StatusCreated, agent, nil)
}

func (s routes) createChat(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var in serviceInput
	if err := decodeBody(r, &in); err != nil {
		return err
	}
	in.Service = strings.TrimSpace(in.Service)
	if len(in.Service) == 0 || len([]rune(in.Service)) > 200 {
		return input("modelService", "Invalid model service")
	}
	if len(in.Agents) == 0 || len(in.Agents) > 50 {
		return input("agents", "Expected between 1 and 50 chat agents")
	}
	for i := range in.Agents {
		entry := &in.Agents[i]
		entry.Model = strings.TrimSpace(entry.Model)
		if entry.Model == "" || len([]rune(entry.Model)) > 200 {
			return input("agents", "Invalid model")
		}
		if entry.Description != nil && len([]rune(*entry.Description)) > 10000 {
			return input("agents", "Description is too long")
		}
		if entry.Effort != nil && !slices.Contains(reasoning, *entry.Effort) {
			return input("agents", "Invalid reasoning effort")
		}
		if err := validateScope(entry.ActionScope); err != nil {
			return err
		}
		if err := validateRoles(entry.ChatRoles); err != nil {
			return err
		}
	}
	for _, entry := range in.Agents {
		if err := s.validateActions(entry.Actions); err != nil {
			return err
		}
	}
	ctx := r.Context()
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	service, err := getModelService(ctx, tx, in.Service)
	if err != nil {
		return err
	}
	if service == nil || !service.enabled {
		return invalid("This model service does not exist or is turned off: turn it on under Model services first.", map[string]any{"reason": "SERVICE_UNAVAILABLE", "field": "modelService"})
	}
	seen := make(map[string]bool, len(in.Agents))
	for i := range in.Agents {
		entry := &in.Agents[i]
		if seen[entry.Model] {
			return invalid(entry.Model+" is listed twice.", map[string]any{"reason": "MODEL_DUPLICATE", "field": "agents"})
		}
		seen[entry.Model] = true
		model := service.models[entry.Model]
		if model["kind"] != "chat" {
			return invalid(fmt.Sprintf("%s offers no chat model %s: add it to the service first.", service.title, entry.Model), map[string]any{"reason": "MODEL_UNAVAILABLE", "field": "agents"})
		}
		entry.Label = str(model["label"])
	}
	agents, err := CreateServiceAgents(ctx, s.h, tx, in.Service, service.title, p.Principal().ID, in.Agents)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.h.Work.Notify()
	return render(w, http.StatusCreated, agents, map[string]any{"total": len(agents)})
}

func (s routes) patch(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var in patchInput
	if err := decodeBody(r, &in); err != nil {
		return err
	}
	if in.Revision < 1 || int64(in.Revision) > 9007199254740991 {
		return input("expectedRevision", "Invalid revision")
	}
	if in.PermissionMode != nil && !slices.Contains([]string{"plan", "acceptEdits", "bypass"}, *in.PermissionMode) {
		return input("permissionMode", "Invalid permission mode")
	}
	if err := validateScope(in.ActionScope); err != nil {
		return err
	}
	if err := s.validateActions(in.Actions); err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	agent, err := patchAgent(ctx, tx, r.PathValue("agentId"), p.Principal().ID, in, changeIDs(s.h.GenerateID))
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.h.Work.Notify()
	return render(w, http.StatusOK, agent, nil)
}

func (s routes) remove(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	tx, err := s.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = deleteAgent(ctx, tx, r.PathValue("agentId"), p.Principal().ID, changeIDs(s.h.GenerateID)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.h.Work.Notify()
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func validateScope(scope *string) error {
	if scope != nil && *scope != "custom" && *scope != "caller_business" {
		return input("actionScope", "Invalid action scope")
	}
	return nil
}

type offeredAction struct {
	key      string
	check    authorization.Check
	options  authorization.ActionOptions
	settings bool
}

func (s routes) offeredActions() []offeredAction {
	actions := s.h.Authz.RegisteredActions()
	result := make([]offeredAction, 0, len(actions))
	for check, options := range actions {
		if check.Resource.Type != "resource" {
			continue
		}
		settings := slices.ContainsFunc(options.Aliases, func(alias authorization.Check) bool { return alias.Resource.Type == "settings" })
		result = append(result, offeredAction{check.Resource.ID + "/" + check.Action, check, options, settings})
	}
	slices.SortFunc(result, func(a, b offeredAction) int { return strings.Compare(a.key, b.key) })
	return result
}

func (s routes) validateActions(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	actions := s.offeredActions()
	for _, key := range keys {
		if key == "" {
			return input("actions", "Action names cannot be empty")
		}
		if !slices.ContainsFunc(actions, func(action offeredAction) bool {
			return action.key == key && !action.options.HumanOnly && action.options.HumanOnlyReason.Key == ""
		}) {
			return forbid("This action cannot be granted to an agent.")
		}
	}
	return nil
}

func actionLabel(label authorization.Label, fallback any) any {
	if label.Key != "" {
		return label
	}
	if label.DefaultValue != "" {
		return map[string]string{"key": label.DefaultValue, "ns": ""}
	}
	return fallback
}

func defaultAgentAction(entry authorization.CatalogAction) bool {
	return entry.Resource.Type == "resource" && entry.Surface != "settings" && !entry.HumanOnly && entry.HumanOnlyReason.Key == "" && entry.AgentDefault
}
func defaultActions(h *host.Host) []string {
	keys := []string{}
	for _, entry := range h.Authz.CatalogActions() {
		if defaultAgentAction(entry) {
			keys = append(keys, entry.Resource.ID+"/"+entry.Action)
		}
	}
	return keys
}

func (s routes) actions(w http.ResponseWriter, _ *http.Request, _ *authorization.Permissions) error {
	actions := s.h.Authz.CatalogActions()
	result := make([]map[string]any, 0, len(actions))
	for _, entry := range actions {
		if entry.Resource.Type != "resource" {
			continue
		}
		id := entry.Resource.ID
		group := actionLabel(entry.ResourceTitle, authorization.Label{Key: id})
		option := map[string]any{"key": id + "/" + entry.Action, "group": id, "groupTitle": group, "surface": entry.Surface}
		if title := actionLabel(entry.Title, nil); title != nil {
			option["title"] = title
		}
		if description := actionLabel(entry.Description, nil); description != nil {
			option["description"] = description
		}
		if risk := entry.DisplayRisk(); risk != "" {
			option["risk"] = risk
		}
		if len(entry.PageLinks) > 0 {
			pages := make([]string, 0, len(entry.PageLinks))
			for _, page := range entry.PageLinks {
				pages = append(pages, page.Page)
			}
			option["pages"] = pages
		}
		if entry.HumanOnly || entry.HumanOnlyReason.Key != "" {
			option["grantable"] = false
			option["reason"] = actionLabel(entry.HumanOnlyReason, "This action requires a person.")
		} else if defaultAgentAction(entry) {
			option["defaultOn"] = true
		}
		result = append(result, option)
	}
	return listResponse(w, result)
}

func (s routes) roles(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	rows, err := s.h.DB.QueryContext(r.Context(), `SELECT "key","title" FROM "authorization_permission_sets" ORDER BY "key"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		var key string
		var title sql.NullString
		if err = rows.Scan(&key, &title); err != nil {
			return err
		}
		var value any = nullable(title)
		if text := i18n([]byte(title.String)); text != nil {
			value = text
		}
		result = append(result, map[string]any{"key": key, "title": value})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return listResponse(w, result)
}

func (s routes) users(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	rows, err := s.h.DB.QueryContext(r.Context(), `SELECT "id","name" FROM "user" WHERE "kind"='person' AND "disabled_at" IS NULL AND "deleted_at" IS NULL ORDER BY "name","id"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return err
		}
		result = append(result, map[string]any{"id": id, "name": name})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return listResponse(w, result)
}

func (s routes) reach(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	user := r.URL.Query().Get("userId")
	if user == "" || len(user) > 64 {
		return input("userId", "Invalid user identifier")
	}
	ctx := r.Context()
	agent, err := required(ctx, s.h.DB, r.PathValue("agentId"))
	if err != nil {
		return err
	}
	person, err := s.h.Authz.Resolve(ctx, authorization.Principal{Type: authorization.UserPrincipal, ID: user})
	if err != nil {
		return err
	}
	selected, _ := agent["actions"].([]string)
	follows := agent["actionScope"] == "caller_business"
	actions := []string{}
	for _, action := range s.offeredActions() {
		if action.options.HumanOnly {
			continue
		}
		if follows {
			if action.settings || action.options.HighRisk {
				continue
			}
		} else if !slices.Contains(selected, action.key) {
			continue
		}
		if person.Can(ctx, action.check) {
			actions = append(actions, action.key)
		}
	}
	return render(w, http.StatusOK, map[string]any{"userId": user, "actions": actions}, nil)
}

func (s routes) vocabulary(w http.ResponseWriter, _ *http.Request, _ *authorization.Permissions) error {
	text := func(key string) map[string]string {
		return map[string]string{"key": key, "ns": "@nocobase/app-plugin-agents"}
	}
	return render(w, http.StatusOK, map[string]any{
		"subjects": []map[string]any{{"kind": "conversation", "title": text("subjects.conversation"), "groupTitle": nil, "path": nil, "groupPath": nil, "triggers": map[string]any{"message": text("runs.trigger.message")}, "preview": true}},
		"sources":  []map[string]any{},
		"scopes":   []map[string]any{{"key": "workdir", "title": text("scopes.workdir"), "description": nil}},
	}, nil)
}
