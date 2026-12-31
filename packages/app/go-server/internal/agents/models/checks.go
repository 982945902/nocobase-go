package models

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"nocobase.local/server/internal/authorization"
)

const checkTimeout = 20 * time.Second

type checkFailure struct {
	Reason     string `json:"reason"`
	Status     int    `json:"status,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Size       int    `json:"size,omitempty"`
	Dimensions int    `json:"dimensions,omitempty"`
}

type checkResult struct {
	OK        bool          `json:"ok"`
	Message   *string       `json:"message"`
	Failure   *checkFailure `json:"failure,omitempty"`
	LooksLike string        `json:"looksLike,omitempty"`
	Reason    string        `json:"reason,omitempty"`
}

func failedCheck(err error) checkResult {
	var problem *ModelError
	if !errors.As(err, &problem) {
		problem = modelFailure("unknown", "unexpected", "The provider request failed.")
	}
	result := checkResult{Message: &problem.Message, Failure: problem.failure}
	if problem.Code == "auth" && problem.Status != http.StatusForbidden {
		result.Reason = "auth"
	}
	if problem.Code == "network" && problem.Status == 0 {
		result.Reason = "network"
	}
	return result
}

type connectionInput struct {
	Service  optional[string] `json:"service"`
	Provider optional[string] `json:"provider"`
	BaseURL  optional[string] `json:"baseUrl"`
	APIKey   optional[string] `json:"apiKey"`
}

type checkInput struct {
	connectionInput
	Model      string           `json:"model"`
	Kind       optional[string] `json:"kind"`
	Dimensions *int             `json:"dimensions"`
}

func (m routes) tried(ctx context.Context, in connectionInput) (connection, error) {
	var saved service
	var err error
	if in.Service.Set {
		id := trimmed(in.Service.Value)
		if id == nil || !checkedName(*id) {
			return connection{}, invalid("Invalid model service name.")
		}
		saved, err = getService(ctx, m.h.DB, *id)
		if errors.Is(err, sql.ErrNoRows) {
			return connection{}, noService()
		}
		if err != nil {
			return connection{}, err
		}
	}
	if in.Provider.Set {
		if in.Provider.Value == nil || providerOf(*in.Provider.Value).Name == "" {
			return connection{}, invalid("No model provider of this type is registered.")
		}
		saved.Provider = *in.Provider.Value
	}
	if saved.Provider == "" {
		return connection{}, invalid("Choose a provider.")
	}
	if in.BaseURL.Set {
		saved.BaseURL, err = normalizeBaseURL(in.BaseURL.Value)
		if err != nil {
			return connection{}, err
		}
	}
	var key *string
	if in.APIKey.Set {
		if in.APIKey.Value != nil && !limit(*in.APIKey.Value, 4000) {
			return connection{}, invalid("The API key is too long.")
		}
		saved.Key = nil
		key = trimmed(in.APIKey.Value)
	}
	c, err := openHostConnection(ctx, m.h, saved, m.keys)
	if key != nil {
		c.key = *key
	}
	return c, err
}

func (m routes) checkConnection(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	var in checkInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	in.Model = strings.TrimSpace(in.Model)
	kind := chat
	if in.Kind.Set {
		if in.Kind.Value == nil || !kindValid(*in.Kind.Value) {
			return invalid("Invalid model kind.")
		}
		kind = *in.Kind.Value
	}
	if in.Model == "" || !limit(in.Model, 200) || in.Dimensions != nil && (*in.Dimensions < 1 || *in.Dimensions > 8192) {
		return invalid("Invalid model or dimensions.")
	}
	c, err := m.tried(r.Context(), in.connectionInput)
	var providerError *ModelError
	if errors.As(err, &providerError) {
		return answer(w, http.StatusOK, failedCheck(err))
	}
	if err != nil {
		return err
	}
	checked := c.check(r.Context(), in.Model, kind, in.Dimensions, true)
	return answer(w, http.StatusOK, checked)
}

func (m routes) checkModel(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	var ref ModelRef
	if err := decode(w, r, &ref); err != nil {
		return err
	}
	ref.ModelService, ref.Model = strings.TrimSpace(ref.ModelService), strings.TrimSpace(ref.Model)
	if !checkedName(ref.ModelService) || ref.Model == "" || !limit(ref.Model, 200) {
		return invalid("Invalid model reference.")
	}
	s, err := getService(r.Context(), m.h.DB, ref.ModelService)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !s.Enabled {
		return answer(w, http.StatusOK, checkResult{Message: new(fmt.Sprintf("The model service %s is not there or is off.", ref.ModelService))})
	}
	if err != nil {
		return err
	}
	if _, offered := offers(s, ref.Model, chat); !offered {
		return answer(w, http.StatusOK, checkResult{Message: new(fmt.Sprintf("The model service %s does not offer the chat model %s.", ref.ModelService, ref.Model))})
	}
	c, err := openHostConnection(r.Context(), m.h, s, m.keys)
	if err != nil {
		return answer(w, http.StatusOK, checkResult{Message: new(err.Error())})
	}
	if c.key == "" && c.provider.KeyRequired {
		return answer(w, http.StatusOK, checkResult{Message: new(fmt.Sprintf("The model service %s has no API key.", ref.ModelService))})
	}
	return answer(w, http.StatusOK, c.check(r.Context(), ref.Model, chat, nil, false))
}

func (c connection) check(ctx context.Context, model, kind string, dimensions *int, detectKind bool) checkResult {
	if !slices.Contains(c.provider.Kinds, kind) {
		err := modelFailure("config", "kindUnsupported", fmt.Sprintf("%s serves no %s models.", c.provider.Title, kind))
		err.failure.Provider = c.provider.Title
		return failedCheck(err)
	}
	if c.key == "" && c.provider.KeyRequired {
		return failedCheck(modelFailure("auth", "noApiKey", "The service has no API key."))
	}
	err := c.checkKind(ctx, model, kind, dimensions)
	if err == nil {
		return checkResult{OK: true}
	}
	result := failedCheck(err)
	var failure *ModelError
	if !detectKind || !errors.As(err, &failure) || !slices.Contains([]string{"config", "badResponse", "unknown"}, failure.Code) {
		return result
	}
	// Providers can answer different checks concurrently, without retrying credentials or network failures.
	type candidate struct {
		kind   string
		result chan error
	}
	others := []candidate{}
	for _, other := range c.provider.Kinds {
		if other == kind {
			continue
		}
		done := make(chan error, 1)
		others = append(others, candidate{other, done})
		go func() { done <- c.checkKind(ctx, model, other, nil) }()
	}
	for _, other := range others {
		if <-other.result == nil && result.LooksLike == "" {
			result.LooksLike = other.kind
		}
	}
	return result
}

func (c connection) checkKind(ctx context.Context, model, kind string, dimensions *int) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	var err error
	switch kind {
	case embedding:
		err = c.checkEmbedding(ctx, model, dimensions)
	case rerank:
		err = c.checkRerank(ctx, model)
	default:
		err = c.checkChat(ctx, model)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return modelFailure("network", "timeout", "The model did not answer in time.")
	}
	return err
}

func (c connection) checkChat(ctx context.Context, model string) error {
	request := StreamRequest{Messages: []Message{{Role: "user", Content: "Answer with one word: ok."}}}
	path, payload, err := c.chatPayload(model, request, false)
	if err != nil {
		return err
	}
	response, err := c.invoke(ctx, http.MethodPost, path, payload, "")
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := readProviderJSON(response, &raw); err != nil || raw == nil || raw["error"] != nil {
		return modelFailure("badResponse", "badResponse", "The provider did not answer with a chat response.")
	}
	for _, field := range []string{"choices", "content", "candidates", "message", "output"} {
		if raw[field] != nil {
			return nil
		}
	}
	return modelFailure("badResponse", "badResponse", "The provider did not answer with a chat response.")
}

func (c connection) checkEmbedding(ctx context.Context, model string, dimensions *int) error {
	path := "/embeddings"
	payload := map[string]any{"model": model, "input": []string{"ok"}}
	if dimensions != nil {
		payload["dimensions"] = *dimensions
	}
	switch c.provider.protocol {
	case "ollama":
		path = "/embed"
	case "google":
		path = "/models/" + url.PathEscape(model) + ":embedContent"
		payload = map[string]any{"content": map[string]any{"parts": []map[string]string{{"text": "ok"}}}}
		if dimensions != nil {
			payload["outputDimensionality"] = *dimensions
		}
	case "cohere":
		path = "/embed"
		payload = map[string]any{"model": model, "texts": []string{"ok"}, "input_type": "search_query", "embedding_types": []string{"float"}}
		if dimensions != nil {
			payload["output_dimension"] = *dimensions
		}
	}
	response, err := c.invoke(ctx, http.MethodPost, path, payload, "")
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := readProviderJSON(response, &raw); err != nil {
		return modelFailure("badResponse", "badResponse", "The provider did not answer with an embedding response.")
	}
	vectorSize := func(v any) int { vector, _ := v.([]any); return len(vector) }
	first := func(v any) any {
		array, ok := v.([]any)
		if ok && len(array) != 0 {
			return array[0]
		}
		return nil
	}
	size := 0
	switch c.provider.protocol {
	case "ollama":
		size = vectorSize(first(raw["embeddings"]))
	case "cohere":
		if values, ok := raw["embeddings"].(map[string]any); ok {
			size = vectorSize(first(values["float"]))
		}
	case "google":
		if value, ok := raw["embedding"].(map[string]any); ok {
			size = vectorSize(value["values"])
		}
	default:
		if value, ok := first(raw["data"]).(map[string]any); ok {
			size = vectorSize(value["embedding"])
		}
	}
	if size == 0 {
		return modelFailure("badResponse", "noVector", "The model answered no vector.")
	}
	if dimensions != nil && size != *dimensions {
		err := modelFailure("badResponse", "wrongDimensions", fmt.Sprintf("The model answered vectors of %d dimensions, not %d.", size, *dimensions))
		err.failure.Size, err.failure.Dimensions = size, *dimensions
		return err
	}
	return nil
}

func (c connection) checkRerank(ctx context.Context, model string) error {
	response, err := c.invoke(ctx, http.MethodPost, "/rerank", map[string]any{"model": model, "query": "ok", "documents": []string{"ok", "no"}}, "")
	if err != nil {
		return err
	}
	var raw struct {
		Results []struct {
			Index *int     `json:"index"`
			Score *float64 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := readProviderJSON(response, &raw); err != nil || len(raw.Results) == 0 {
		return modelFailure("badResponse", "badResponse", "The provider did not answer with a ranking.")
	}
	for _, item := range raw.Results {
		if item.Index == nil || *item.Index < 0 || *item.Index > 1 || item.Score == nil {
			return modelFailure("badResponse", "badResponse", "The provider did not answer with a ranking.")
		}
	}
	return nil
}

type discoveryItem struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

func (m routes) discoverModels(w http.ResponseWriter, r *http.Request, _ *authorization.Permissions) error {
	var in connectionInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	c, err := m.tried(r.Context(), in)
	var providerError *ModelError
	if errors.As(err, &providerError) {
		return answer(w, http.StatusOK, failedCheck(err))
	}
	if err != nil {
		return err
	}
	items, err := c.discover(r.Context())
	if err != nil {
		return answer(w, http.StatusOK, failedCheck(err))
	}
	return answer(w, http.StatusOK, map[string]any{"ok": true, "items": items})
}

func (c connection) discover(ctx context.Context) ([]discoveryItem, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	path, field := "/models", "data"
	switch c.provider.protocol {
	case "anthropic":
		path += "?limit=1000"
	case "google":
		path, field = "/models?pageSize=1000", "models"
	case "cohere":
		path, field = "/models?page_size=1000", "models"
		if strings.HasSuffix(c.baseURL, "/v2") {
			c.baseURL = strings.TrimSuffix(c.baseURL, "/v2") + "/v1"
		}
	case "ollama":
		path, field = "/tags", "models"
	}
	response, err := c.invoke(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	var rawEntries []struct {
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Methods []string `json:"supportedGenerationMethods"`
	}
	// Other fields, such as Gemini's nextPageToken, may have different types.
	var object map[string]json.RawMessage
	if err := readProviderJSON(response, &object); err != nil {
		return nil, modelFailure("badResponse", "invalidModelList", "The provider’s model list is not JSON.")
	}
	if err := json.Unmarshal(object[field], &rawEntries); err != nil && object[field] != nil {
		return nil, modelFailure("badResponse", "invalidModelList", "The provider’s model list is invalid.")
	}
	seen := map[string]bool{}
	items := []discoveryItem{}
	for _, item := range rawEntries {
		id := item.ID
		switch c.provider.protocol {
		case "google":
			if !slices.Contains(item.Methods, "generateContent") {
				continue
			}
			id = strings.TrimPrefix(item.Name, "models/")
		case "cohere", "ollama":
			id = item.Name
		}
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		kind := chat
		lower := strings.ToLower(id)
		if strings.Contains(lower, "rerank") {
			kind = rerank
		} else if strings.Contains(lower, "embed") {
			kind = embedding
		}
		if !slices.Contains(c.provider.Kinds, kind) {
			kind = c.provider.Kinds[0]
		}
		items = append(items, discoveryItem{id, kind})
	}
	slices.SortFunc(items, func(a, b discoveryItem) int { return strings.Compare(strings.ToLower(a.ID), strings.ToLower(b.ID)) })
	return items, nil
}
