package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/database"
)

// Selection identifies a configured service and one of its chat models.
type Selection struct{ ProviderID, ModelID string }

// Select resolves a requested or default chat model without opening its credentials.
func Select(ctx context.Context, h *host.Host, _, providerID, modelID string) (Selection, error) {
	if selection, demo, err := demoModelSelection(ctx, h); demo {
		return selection, err
	}
	providerID, modelID = strings.TrimSpace(providerID), strings.TrimSpace(modelID)
	services, err := allServices(ctx, h.DB)
	if err != nil {
		return Selection{}, err
	}
	if providerID == "" && modelID == "" {
		var defaults modelDefaults
		if err := readSetting(ctx, h.DB, "models", &defaults); err != nil {
			return Selection{}, err
		}
		if choice := effectiveModel(services, defaults.Chat); choice != nil {
			return Selection{choice.ModelService, choice.Model}, nil
		}
		return Selection{}, invalidField("model", "NO_CHAT_MODEL", "No enabled chat model is configured.")
	}
	for _, s := range services {
		if s.Name != providerID {
			continue
		}
		if _, found := offers(s, modelID, chat); found {
			return Selection{providerID, modelID}, nil
		}
	}
	return Selection{}, invalidField("model", "MODEL_UNAVAILABLE", "No enabled model service offers this chat model.")
}

type PanelSelection struct {
	Selection
	Effort    *string
	WebSearch bool
}

// SelectPanel checks the existing agent as well as any proposed replacement against the same catalog.
func SelectPanel(ctx context.Context, h *host.Host, p *authorization.Permissions, current, requested *ModelRef) (PanelSelection, error) {
	if selection, demo, err := demoModelSelection(ctx, h); demo {
		return PanelSelection{Selection: selection}, err
	}
	services, err := allServices(ctx, h.DB)
	if err != nil {
		return PanelSelection{}, err
	}
	agents, err := serviceAgents(ctx, h.DB, services, p)
	if err != nil {
		return PanelSelection{}, err
	}
	find := func(ref ModelRef) *serviceAgent {
		for i := range agents {
			if agents[i].ModelRef == ref {
				return &agents[i]
			}
		}
		return nil
	}
	unavailable := func(reason, message string) (PanelSelection, error) {
		return PanelSelection{}, modelAPIError(apierror.InvalidArgument, "INVALID_REQUEST", message, map[string]any{"reason": reason})
	}
	var agent *serviceAgent
	if current != nil || requested != nil {
		for _, ref := range []*ModelRef{current, requested} {
			if ref == nil || agent != nil && agent.ModelRef == *ref {
				continue
			}
			agent = find(*ref)
			if agent == nil {
				return unavailable("CHAT_AGENT_UNAVAILABLE", "This conversation’s agent is no longer available: you can read the conversation, but not continue it. Start a new one with another agent.")
			}
		}
	} else {
		var defaults modelDefaults
		if err := readSetting(ctx, h.DB, "models", &defaults); err != nil {
			return PanelSelection{}, err
		}
		preferred := effectiveModel(services, defaults.Chat)
		if preferred == nil {
			return unavailable("NO_CHAT_MODEL", "No enabled chat model is configured.")
		}
		if len(agents) == 0 {
			return unavailable("NO_CHAT_AGENT", "No Chat Agent is available to you: ask an administrator to add one on the Agent page.")
		}
		agent = find(*preferred)
		if agent == nil {
			agent = &agents[0]
		}
	}
	return PanelSelection{Selection: Selection{agent.ModelService, agent.Model}, Effort: agent.Effort, WebSearch: agent.WebSearch}, nil
}

type chatAgent struct {
	ID          string  `json:"id"`
	Description *string `json:"description"`
	Effort      *string `json:"effort"`
	WebSearch   bool    `json:"webSearch"`
}

type serviceAgent struct {
	chatAgent
	Name string
	ModelRef
}

func allowedAudience(roles []string, p *authorization.Permissions) bool {
	if len(roles) == 0 || p.IsUnrestricted() {
		return true
	}
	sets := p.PermissionSets()
	return slices.ContainsFunc(roles, func(role string) bool { return slices.Contains(sets, role) })
}

func serviceAgents(ctx context.Context, db store, services []service, p *authorization.Permissions) ([]serviceAgent, error) {
	rows, err := db.QueryContext(ctx, `SELECT "id", "name", "description", "model_entries", "chat_roles" FROM "ag_agents" WHERE "source" = 'service' AND "status" = 'enabled' AND "deleted_at" IS NULL ORDER BY "name", "id"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []serviceAgent{}
	for rows.Next() {
		var a serviceAgent
		var entriesRaw, rolesRaw []byte
		if err := rows.Scan(&a.ID, &a.Name, &a.Description, &entriesRaw, &rolesRaw); err != nil {
			return nil, err
		}
		var roles []string
		if len(rolesRaw) > 0 {
			if err := json.Unmarshal(rolesRaw, &roles); err != nil {
				return nil, err
			}
		}
		if !allowedAudience(roles, p) {
			continue
		}
		var entries []struct {
			ModelRef
			Effort    *string `json:"effort"`
			WebSearch *bool   `json:"webSearch"`
		}
		if err := json.Unmarshal(entriesRaw, &entries); err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			continue
		}
		entry := entries[0]
		a.ModelRef, a.Effort = entry.ModelRef, entry.Effort
		a.WebSearch = entry.WebSearch == nil || *entry.WebSearch
		for _, s := range services {
			if s.Name != a.ModelService {
				continue
			}
			provider := providerOf(s.Provider)
			if s.Key == nil && (provider.Name == "" || provider.KeyRequired) {
				break
			}
			if _, ok := offers(s, a.Model, chat); ok {
				result = append(result, a)
			}
			break
		}
	}
	return result, rows.Err()
}

func (m routes) catalog(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	kind := r.URL.Query().Get("kind")
	if !r.URL.Query().Has("kind") {
		kind = chat
	}
	if !kindValid(kind) {
		return invalid("Invalid model kind.")
	}
	isChat := r.URL.Path == "/api/agents/models"
	data := []catalogService{}
	if isChat && kind != chat {
		return list(w, data, 0)
	}
	services, err := allServices(r.Context(), m.h.DB)
	if err != nil {
		return err
	}
	usable := map[ModelRef]serviceAgent{}
	if isChat {
		agents, err := serviceAgents(r.Context(), m.h.DB, services, p)
		if err != nil {
			return err
		}
		for _, a := range agents {
			if _, exists := usable[a.ModelRef]; !exists {
				usable[a.ModelRef] = a
			}
		}
	}
	for _, s := range services {
		if !s.Enabled {
			continue
		}
		view := s.catalog(kind)
		if isChat {
			filtered := view.Models[:0]
			for _, model := range view.Models {
				if a, found := usable[ModelRef{s.Name, model.Value}]; found {
					model.Agent, model.Label = &a.chatAgent, a.Name
					filtered = append(filtered, model)
				}
			}
			view.Models = filtered
		}
		if len(view.Models) > 0 {
			data = append(data, view)
		}
	}
	if isChat {
		type panelService struct {
			Name   string        `json:"name"`
			Models []modelOption `json:"models"`
		}
		panel := make([]panelService, 0, len(data))
		for _, item := range data {
			panel = append(panel, panelService{item.Name, item.Models})
		}
		return list(w, panel, len(panel))
	}
	return list(w, data, len(data))
}

type chatSettings struct {
	DefaultAgentID *string `json:"defaultAgentId"`
}

func (m routes) chatSettings(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	ctx := r.Context()
	var settings chatSettings
	if err := readSetting(ctx, m.h.DB, "chat", &settings); err != nil {
		return err
	}
	if r.URL.Path == "/api/settings/agents/chatSettings" {
		return answer(w, http.StatusOK, settings)
	}
	services, err := allServices(ctx, m.h.DB)
	if err != nil {
		return err
	}
	agents, err := serviceAgents(ctx, m.h.DB, services, p)
	if err != nil {
		return err
	}
	effective := chatSettings{}
	if settings.DefaultAgentID == nil || *settings.DefaultAgentID == "online" {
		if len(agents) != 0 {
			effective.DefaultAgentID = &agents[0].ID
		}
	} else {
		id := *settings.DefaultAgentID
		if slices.ContainsFunc(agents, func(a serviceAgent) bool { return a.ID == id }) {
			effective.DefaultAgentID = &id
		} else {
			var status, source string
			var entries, rolesRaw []byte
			err := m.h.DB.QueryRowContext(ctx, `SELECT "status", COALESCE("source", ''), "model_entries", "chat_roles" FROM "ag_agents" WHERE "id" = ? AND "deleted_at" IS NULL`, id).Scan(&status, &source, &entries, &rolesRaw)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && source == "runner" && status == "enabled" {
				var roles []string
				var models []json.RawMessage
				if len(rolesRaw) > 0 {
					if err := json.Unmarshal(rolesRaw, &roles); err != nil {
						return err
					}
				}
				if err := json.Unmarshal(entries, &models); err != nil {
					return err
				}
				if len(models) > 0 && allowedAudience(roles, p) {
					effective.DefaultAgentID = &id
				}
			}
		}
	}
	return answer(w, http.StatusOK, effective)
}

func (m routes) patchChatSettings(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	var patch struct {
		DefaultAgentID optional[string] `json:"defaultAgentId"`
	}
	if err := decode(w, r, &patch); err != nil {
		return err
	}
	if !patch.DefaultAgentID.Set {
		var settings chatSettings
		if err := readSetting(r.Context(), m.h.DB, "chat", &settings); err != nil {
			return err
		}
		return answer(w, http.StatusOK, settings)
	}
	id := patch.DefaultAgentID.Value
	if id != nil && !checkedName(*id) {
		return invalidField("defaultAgentId", "", "Invalid default agent identifier.")
	}
	ctx := r.Context()
	tx, err := m.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	online := id != nil && *id == "online"
	if online || database.IsOracle(m.h.DB) {
		if err := lockSettings(ctx, m.h.DB, tx, "models"); err != nil {
			return err
		}
	}
	if online {
		services, err := allServices(ctx, tx)
		if err != nil {
			return err
		}
		if effectiveModel(services, nil) == nil {
			return invalidField("defaultAgentId", "NO_CHAT_MODEL", "No enabled chat model is configured.")
		}
	} else if id != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE "ag_agents" SET "revision" = "revision" WHERE "id" = ?`, *id); err != nil {
			return err
		}
		var status string
		var rolesRaw []byte
		err := tx.QueryRowContext(ctx, `SELECT "status", "chat_roles" FROM "ag_agents" WHERE "id" = ? AND "deleted_at" IS NULL`, *id).Scan(&status, &rolesRaw)
		if errors.Is(err, sql.ErrNoRows) || err == nil && status != "enabled" {
			return invalidField("defaultAgentId", "", "defaultAgentId names no enabled agent.")
		}
		if err != nil {
			return err
		}
		var roles []string
		if len(rolesRaw) > 0 {
			if err := json.Unmarshal(rolesRaw, &roles); err != nil {
				return err
			}
		}
		if len(roles) != 0 {
			return invalidField("defaultAgentId", "AGENT_CHAT_LIMITED", "The team default agent must be one everyone may chat with.")
		}
	}
	settings := chatSettings{id}
	if err := writeSetting(ctx, m.h.DB, tx, "chat", settings, new(p.Principal().ID)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return answer(w, http.StatusOK, settings)
}
