// Package models manages the model services and catalogs used by Agents.
package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"nocobase.local/server/internal/agents/host"
	"nocobase.local/server/internal/agents/roster"
	"nocobase.local/server/internal/apierror"
	"nocobase.local/server/internal/authorization"
	"nocobase.local/server/internal/secrets"
)

const (
	agentsRead   = "agents.agents"
	servicesRead = "agents.services"
	pricesRead   = "agents.prices"
)

type routes struct {
	h    *host.Host
	keys secrets.Keyring
}

type action func(http.ResponseWriter, *http.Request, *authorization.Permissions) error

func Register(mux *http.ServeMux, h *host.Host) error {
	keys, err := keyring(h)
	if err != nil {
		return err
	}
	m := routes{h, keys}
	register := func(pattern, resource, operation string, run action) {
		mux.HandleFunc(pattern, apierror.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			resolve := h.Permissions
			if resource == "" {
				resolve = h.Person
			}
			p, err := resolve(r)
			if err != nil {
				return err
			}
			check := authorization.ActionAccess(resource, operation)
			if resource == servicesRead {
				if !p.Can(r.Context(), check) {
					return modelAPIError(apierror.PermissionDenied, "FORBIDDEN", "This needs "+resource+" "+operation+" permission.", nil)
				}
			} else if resource != "" {
				if err := p.Require(r.Context(), check); err != nil {
					return err
				}
			}
			return run(w, r, p)
		}))
	}
	register("GET /api/agents/modelProviders", servicesRead, "read", func(w http.ResponseWriter, _ *http.Request, _ *authorization.Permissions) error {
		providers := listProviders()
		return list(w, providers, len(providers))
	})
	register("GET /api/agents/services", servicesRead, "read", m.services)
	register("POST /api/agents/services", servicesRead, "manage", m.saveService)
	register("PATCH /api/agents/services/{serviceName}", servicesRead, "manage", m.saveService)
	register("DELETE /api/agents/services/{serviceName}", servicesRead, "manage", m.removeService)
	register("POST /api/agents/checkConnection", servicesRead, "manage", m.checkConnection)
	register("POST /api/agents/discoverModels", servicesRead, "manage", m.discoverModels)
	register("POST /api/agents/checkModel", agentsRead, "read", m.checkModel)
	register("GET /api/agents/models", "", "", m.catalog)
	register("GET /api/settings/agents/models", agentsRead, "read", m.catalog)
	register("GET /api/agents/availableModels", agentsRead, "read", m.availableModels)
	register("GET /api/agents/prices", pricesRead, "read", m.getPrices)
	register("PUT /api/agents/prices", pricesRead, "manage", m.putPrices)
	register("GET /api/agents/chatSettings", "", "", m.chatSettings)
	register("PATCH /api/agents/chatSettings", agentsRead, "manage", m.patchChatSettings)
	register("GET /api/settings/agents/chatSettings", agentsRead, "read", m.chatSettings)
	return nil
}

func invalid(message string) error {
	return modelAPIError(apierror.InvalidArgument, "INVALID_REQUEST", message, nil)
}

func invalidField(field, reason, message string) error {
	details := map[string]any{"field": field}
	if reason != "" {
		details["reason"] = reason
	}
	return modelAPIError(apierror.InvalidArgument, "INVALID_REQUEST", message, details)
}

func noService() error {
	return modelAPIError(apierror.NotFoundStatus, "MODEL_SERVICE_NOT_FOUND", "Model service not found.", nil)
}

func modelAPIError(status apierror.Status, reason, message string, metadata map[string]any) error {
	return apierror.New(apierror.Options{Status: status, Reason: reason, Domain: "agents", Message: message, Metadata: metadata})
}

func answer(w http.ResponseWriter, status int, data any) error {
	return respond(w, status, map[string]any{"data": data})
}

func list(w http.ResponseWriter, data any, count int) error {
	return respond(w, http.StatusOK, map[string]any{"data": data, "meta": map[string]int{"total": count}})
}

func respond(w http.ResponseWriter, status int, body any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}

func decode(w http.ResponseWriter, r *http.Request, input any) error {
	// The largest accepted request is a price book of up to 2,000 entries.
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(input); err != nil {
		return invalid("Invalid request body.")
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return invalid("Invalid request body.")
	}
	return nil
}

// optional distinguishes an omitted property from a JSON null.
type optional[T any] struct {
	Set   bool
	Value *T
}

func (o *optional[T]) UnmarshalJSON(raw []byte) error {
	o.Set = true
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	return d.Decode(&o.Value)
}

func (m routes) services(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	records, err := allServices(r.Context(), m.h.DB)
	if err != nil {
		return err
	}
	views := make([]serviceView, 0, len(records))
	for _, s := range records {
		views = append(views, s.view())
	}
	return list(w, views, len(views))
}

func checkedName(s string) bool { return s != "" && limit(s, 64) }

func (m routes) saveService(w http.ResponseWriter, r *http.Request, p *authorization.Permissions) error {
	creating := r.Method == http.MethodPost
	name := r.PathValue("serviceName")
	if !creating {
		if err := validateServiceName(name); err != nil {
			return err
		}
	}
	fields, err := readServiceFields(w, r, creating)
	if err != nil {
		return err
	}
	s, added, err := m.writeService(r.Context(), creating, name, fields)
	if err != nil {
		return err
	}
	view := s.view()
	if fields.AddChatAgents {
		view.ChatAgents = m.addChatAgents(r.Context(), p, s, added)
	}
	status := http.StatusOK
	if creating {
		status = http.StatusCreated
	}
	return answer(w, status, view)
}

func (m routes) writeService(ctx context.Context, creating bool, name string, fields serviceFields) (service, []modelInput, error) {
	tx, err := m.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return service{}, nil, err
	}
	defer tx.Rollback()
	// The settings lock serializes service mutations and the initial default.
	if err := lockSettings(ctx, m.h.DB, tx, "models"); err != nil {
		return service{}, nil, err
	}
	s := service{Provider: fields.Provider, Enabled: true, Models: []modelInput{}}
	sortOrder := 0
	if creating {
		base := nameFrom(*fields.Title, fields.Provider)
		rows, err := tx.QueryContext(ctx, `SELECT "name", "sort" FROM "ag_model_services"`)
		if err != nil {
			return s, nil, err
		}
		names := map[string]bool{}
		for rows.Next() {
			var existing string
			var order int
			if err := rows.Scan(&existing, &order); err != nil {
				rows.Close()
				return s, nil, err
			}
			names[existing] = true
			sortOrder = max(sortOrder, order)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return s, nil, err
		}
		rows.Close()
		name = base
		for i := 2; names[name]; i++ {
			name = base + "-" + strconv.Itoa(i)
		}
		s.Name = name
	} else {
		s, err = getService(ctx, tx, name)
		if errors.Is(err, sql.ErrNoRows) {
			err = noService()
		}
		if err != nil {
			return s, nil, err
		}
	}
	before := s.Models
	if fields.Title != nil {
		s.Title = *fields.Title
	}
	if fields.Enabled != nil {
		s.Enabled = *fields.Enabled
	}
	if fields.BaseURL.Set || creating {
		s.BaseURL, err = normalizeBaseURL(fields.BaseURL.Value)
		if err != nil {
			return s, nil, err
		}
		if s.BaseURL == nil && providerOf(s.Provider).DefaultBaseURL == nil {
			return s, nil, invalid("This provider needs a base URL.")
		}
	}
	if fields.APIKey.Set {
		s.Key, err = saveKey(m.keys, name, trimmed(fields.APIKey.Value))
		if err != nil {
			return s, nil, err
		}
	}
	if fields.Models != nil {
		s.Models = fields.Models
	}
	if fields.AddModels != nil {
		s.Models = slices.Concat(s.Models, fields.AddModels)
	}
	if fields.Models != nil || fields.AddModels != nil {
		s.Models, err = cleanModels(s.Provider, s.Models)
		if err != nil {
			return s, nil, err
		}
	}
	encoded, err := json.Marshal(s.Models)
	if err != nil {
		return s, nil, err
	}
	if creating {
		stamp := now()
		_, err = tx.ExecContext(ctx, `INSERT INTO "ag_model_services" ("name", "title", "provider", "base_url", "api_key_encrypted", "enabled", "models", "sort", "created_at", "updated_at") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, s.Name, s.Title, s.Provider, s.BaseURL, s.Key, s.Enabled, string(encoded), sortOrder+1, stamp, stamp)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE "ag_model_services" SET "title" = ?, "base_url" = ?, "api_key_encrypted" = ?, "enabled" = ?, "models" = ?, "updated_at" = ? WHERE "name" = ?`, s.Title, s.BaseURL, s.Key, s.Enabled, string(encoded), now(), name)
	}
	if err != nil {
		return s, nil, err
	}
	if err := ensureDefault(ctx, m.h.DB, tx); err != nil {
		return s, nil, err
	}
	if err := tx.Commit(); err != nil {
		return s, nil, err
	}
	added := []modelInput{}
	for _, item := range s.Models {
		if !slices.ContainsFunc(before, func(old modelInput) bool { return item.Value == old.Value }) {
			added = append(added, item)
		}
	}
	return s, added, nil
}

func (m routes) removeService(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	name := r.PathValue("serviceName")
	if err := validateServiceName(name); err != nil {
		return err
	}
	tx, err := m.h.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockSettings(r.Context(), m.h.DB, tx, "models"); err != nil {
		return err
	}
	result, err := tx.ExecContext(r.Context(), `DELETE FROM "ag_model_services" WHERE "name" = ?`, name)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return noService()
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type agentSaveFailure struct {
	Model   string `json:"model"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

type agentSaveResult struct {
	Status   string             `json:"status"`
	Added    []string           `json:"added"`
	Existing []string           `json:"existing"`
	Failed   []agentSaveFailure `json:"failed"`
}

func (m routes) addChatAgents(ctx context.Context, p *authorization.Permissions, s service, added []modelInput) *agentSaveResult {
	result := &agentSaveResult{"done", []string{}, []string{}, []agentSaveFailure{}}
	if !s.Enabled {
		result.Status = "serviceOff"
		return result
	}
	if !p.Can(ctx, authorization.ActionAccess(agentsRead, "manage")) {
		result.Status = "forbidden"
		return result
	}
	for _, model := range added {
		if model.Kind != chat {
			continue
		}
		err := m.addChatAgent(ctx, p.Principal().ID, s.Name, model.Value)
		if err == nil {
			result.Added = append(result.Added, model.Value)
			continue
		}
		var public *apierror.Error
		if errors.As(err, &public) {
			fields := public.Payload("")
			reason, _ := fields.Metadata["reason"].(string)
			if reason == "" {
				reason = fields.Reason
			}
			if reason == "AGENT_EXISTS" {
				result.Existing = append(result.Existing, model.Value)
				continue
			}
			result.Failed = append(result.Failed, agentSaveFailure{model.Value, reason, fields.Message})
		} else {
			result.Failed = append(result.Failed, agentSaveFailure{model.Value, "UNEXPECTED", "The agent could not be added. Try again."})
		}
	}
	return result
}

func (m routes) addChatAgent(ctx context.Context, actor, serviceName, model string) error {
	tx, err := m.h.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockSettings(ctx, m.h.DB, tx, "models"); err != nil {
		return err
	}
	current, err := getService(ctx, tx, serviceName)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !current.Enabled {
		return invalidField("modelService", "SERVICE_UNAVAILABLE", "This model service does not exist or is turned off.")
	}
	if err != nil {
		return err
	}
	offered, ok := offers(current, model, chat)
	if !ok {
		return invalidField("agents", "MODEL_UNAVAILABLE", "The service no longer offers this chat model.")
	}
	_, err = roster.CreateServiceAgents(ctx, m.h, tx, serviceName, current.Title, actor, []roster.ServiceAgentInput{{Model: model, Label: offered.Label}})
	if err != nil {
		return err
	}
	return tx.Commit()
}
