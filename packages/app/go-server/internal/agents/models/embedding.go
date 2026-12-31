package models

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"nocobase.local/server/internal/agents/host"
)

// EmbeddingModel describes a configured model that supports embedding.
type EmbeddingModel struct {
	Value      string `json:"value"`
	Label      string `json:"label"`
	Dimensions *int   `json:"dimensions"`
}

type EmbeddingService struct {
	Name     string           `json:"name"`
	Title    string           `json:"title"`
	Provider string           `json:"provider"`
	Models   []EmbeddingModel `json:"models"`
}

type EmbeddingIdentity struct {
	Provider   string
	BaseURL    *string
	Dimensions *int
}

var ErrEmbeddingModelUnknown = errors.New("unknown embedding model")

// EmbeddingCatalog reads the model directory without opening credentials.
func EmbeddingCatalog(ctx context.Context, h *host.Host) ([]EmbeddingService, error) {
	if embeddingUnavailableInDemo(h) {
		return []EmbeddingService{}, nil
	}
	services, err := allServices(ctx, h.DB)
	if err != nil {
		return nil, err
	}
	output := []EmbeddingService{}
	for _, service := range services {
		if !service.Enabled || !slices.Contains(providerOf(service.Provider).Kinds, embedding) {
			continue
		}
		item := EmbeddingService{Name: service.Name, Title: service.Title, Provider: service.Provider, Models: []EmbeddingModel{}}
		for _, m := range service.Models {
			if m.Kind == embedding {
				item.Models = append(item.Models, EmbeddingModel{m.Value, m.Label, m.Dimensions})
			}
		}
		output = append(output, item)
	}
	return output, nil
}

// The demo model is chat-only and must never proxy real model embeddings.
func embeddingUnavailableInDemo(h *host.Host) bool {
	return h.Config.HasPlugin("demo-mode") && h.Config.Setting("demoMode.enabled").Value == true
}

func resolveEmbedding(ctx context.Context, h *host.Host, ref ModelRef) (service, EmbeddingIdentity, error) {
	if !checkedName(ref.ModelService) || ref.Model == "" || !limit(ref.Model, 200) {
		return service{}, EmbeddingIdentity{}, ErrEmbeddingModelUnknown
	}
	if embeddingUnavailableInDemo(h) {
		return service{}, EmbeddingIdentity{}, ErrEmbeddingModelUnknown
	}
	s, err := getService(ctx, h.DB, ref.ModelService)
	if errors.Is(err, sql.ErrNoRows) {
		return s, EmbeddingIdentity{}, ErrEmbeddingModelUnknown
	}
	if err != nil {
		return s, EmbeddingIdentity{}, err
	}
	if !s.Enabled || !slices.Contains(providerOf(s.Provider).Kinds, embedding) {
		return s, EmbeddingIdentity{}, ErrEmbeddingModelUnknown
	}
	identity := EmbeddingIdentity{Provider: s.Provider, BaseURL: s.BaseURL}
	for _, m := range s.Models {
		if m.Value != ref.Model {
			continue
		}
		if m.Kind != embedding {
			return s, EmbeddingIdentity{}, ErrEmbeddingModelUnknown
		}
		identity.Dimensions = m.Dimensions
		break
	}
	return s, identity, nil
}

// ResolveEmbeddingModel identifies the resource used for index-generation fencing.
// An enabled embedding service may embed a model absent from its model catalog.
func ResolveEmbeddingModel(ctx context.Context, h *host.Host, ref ModelRef) (EmbeddingIdentity, error) {
	_, identity, err := resolveEmbedding(ctx, h, ref)
	return identity, err
}

func nextID(h *host.Host) (string, error) {
	if h.GenerateID != nil {
		return h.GenerateID()
	}
	return uuid.NewString(), nil
}

// Embed sends only an explicit configured model reference through the standard
// credentials, model-provider transport and deployment policy.
func Embed(ctx context.Context, h *host.Host, ref ModelRef, values []string, query bool) ([][]float32, error) {
	if len(values) == 0 || len(values) > 128 {
		return nil, errors.New("invalid embedding batch size")
	}
	s, identity, err := resolveEmbedding(ctx, h, ref)
	if err != nil {
		return nil, err
	}
	keys, err := keyring(h)
	if err != nil {
		return nil, err
	}
	c, err := openHostConnection(ctx, h, s, keys)
	if err != nil {
		return nil, err
	}
	if c.provider.KeyRequired && c.key == "" {
		return nil, modelFailure("auth", "keyRequired", "Set an API key for this model service.")
	}
	usageID, err := nextID(h)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	batchSize := len(values)
	if c.provider.Name == "alibaba" {
		batchSize = min(10, batchSize)
	}
	var result [][]float32
	var tokens int64
	for len(values) > 0 {
		n := min(batchSize, len(values))
		vectors, err := c.embed(ctx, ref.Model, identity.Dimensions, values[:n], query, &tokens)
		if err != nil {
			return nil, err
		}
		result = append(result, vectors...)
		values = values[n:]
	}
	source := "knowledge.indexing"
	if query {
		source = "knowledge.search"
	}
	stamp := now()
	if _, err := h.DB.ExecContext(ctx, `INSERT INTO ag_model_usage(id,purpose,source,model_service,model,input_tokens,units,day,created_at) VALUES (?,'embedding',?,?,?,?,?,?,?)`, usageID, source, ref.ModelService, ref.Model, max(0, tokens), len(result), string(stamp[:10]), stamp); err != nil {
		return nil, err
	}
	return result, nil
}

func (c connection) embed(ctx context.Context, model string, dimensions *int, values []string, query bool, tokens *int64) ([][]float32, error) {
	endpoint := "/embeddings"
	request := map[string]any{"model": model, "input": values}
	if dimensions != nil {
		request["dimensions"] = *dimensions
	}
	switch c.provider.protocol {
	case "ollama":
		endpoint = "/embed"
	case "google":
		modelPath := "models/" + strings.TrimPrefix(model, "models/")
		endpoint = "/models/" + url.PathEscape(strings.TrimPrefix(model, "models/")) + ":batchEmbedContents"
		requests := make([]map[string]any, len(values))
		for i, value := range values {
			requests[i] = map[string]any{"model": modelPath, "content": map[string]any{"parts": []map[string]string{{"text": value}}}}
			if dimensions != nil {
				requests[i]["outputDimensionality"] = *dimensions
			}
		}
		request = map[string]any{"requests": requests}
	case "cohere":
		endpoint = "/embed"
		inputType := "search_document"
		if query {
			inputType = "search_query"
		}
		request = map[string]any{"model": model, "texts": values, "input_type": inputType, "embedding_types": []string{"float"}}
		if dimensions != nil {
			request["output_dimension"] = *dimensions
		}
	}
	response, err := c.invoke(ctx, http.MethodPost, endpoint, request, "")
	if err != nil {
		return nil, err
	}
	invalid := func() error {
		return modelFailure("badResponse", "badResponse", "The provider did not answer with valid embeddings.")
	}
	var output [][]float32
	switch c.provider.protocol {
	case "ollama":
		var body struct {
			Embeddings      [][]float32 `json:"embeddings"`
			PromptEvalCount int64       `json:"prompt_eval_count"`
		}
		if err := readProviderJSON(response, &body); err != nil {
			return nil, invalid()
		}
		output = body.Embeddings
		*tokens += body.PromptEvalCount
	case "google":
		var body struct {
			Embeddings []struct {
				Values []float32 `json:"values"`
			} `json:"embeddings"`
		}
		if err := readProviderJSON(response, &body); err != nil {
			return nil, invalid()
		}
		output = make([][]float32, len(body.Embeddings))
		for i, vector := range body.Embeddings {
			output[i] = vector.Values
		}
	case "cohere":
		var body struct {
			Embeddings struct {
				Float [][]float32 `json:"float"`
			} `json:"embeddings"`
			Meta struct {
				BilledUnits struct {
					InputTokens int64 `json:"input_tokens"`
				} `json:"billed_units"`
			} `json:"meta"`
		}
		if err := readProviderJSON(response, &body); err != nil {
			return nil, invalid()
		}
		output = body.Embeddings.Float
		*tokens += body.Meta.BilledUnits.InputTokens
	default:
		var body struct {
			Data []struct {
				Index     *int      `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
			Usage struct {
				PromptTokens int64 `json:"prompt_tokens"`
				TotalTokens  int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := readProviderJSON(response, &body); err != nil {
			return nil, invalid()
		}
		output = make([][]float32, len(body.Data))
		usage := body.Usage.PromptTokens
		if usage == 0 {
			usage = body.Usage.TotalTokens
		}
		*tokens += usage
		for i, item := range body.Data {
			if item.Index != nil {
				i = *item.Index
			}
			if i < 0 || i >= len(output) || output[i] != nil {
				return nil, invalid()
			}
			output[i] = item.Embedding
		}
	}
	if len(output) != len(values) {
		return nil, invalid()
	}
	dimension := len(output[0])
	if dimension < 1 || dimension > 8192 {
		return nil, invalid()
	}
	if dimensions != nil && dimension != *dimensions {
		return nil, modelFailure("badResponse", "wrongDimensions", fmt.Sprintf("The model answered vectors of %d dimensions, not %d.", dimension, *dimensions))
	}
	for _, vector := range output {
		if len(vector) != dimension {
			return nil, invalid()
		}
		nonzero := false
		for _, component := range vector {
			if math.IsNaN(float64(component)) || math.IsInf(float64(component), 0) {
				return nil, invalid()
			}
			nonzero = nonzero || component != 0
		}
		if !nonzero {
			return nil, invalid()
		}
	}
	return output, nil
}
