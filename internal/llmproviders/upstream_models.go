package llmproviders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	maxUpstreamModelsBodyBytes = 1 << 20
	anthropicVersion           = "2023-06-01"
)

var ErrUpstreamModels = errors.New("failed to list models from provider")

type upstreamModelsResponse struct {
	Data    []json.RawMessage `json:"data"`
	Success *bool             `json:"success"`
	Error   json.RawMessage   `json:"error"`
}

type upstreamModel struct {
	ID string `json:"id"`
}

func ListUpstreamModels(ctx context.Context, client *http.Client, upstream Upstream, settings config.OptionalLLMProvidersConfig) (db.LLMModels, error) {
	if client == nil {
		return nil, ErrUpstreamModels
	}
	parsed, err := config.ParseLLMProviderBaseURL(upstream.BaseURL)
	if err != nil {
		return nil, err
	}
	fields := settings.FieldsForBaseURL(parsed)
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/v1/models"
	if parsed.Host == "api.deepseek.com" && parsed.Path == "/anthropic/v1/models" {
		parsed.Path = "/models"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUpstreamModels, err.Error())
	}
	request.Header.Set("Accept", "application/json")
	upstream.ApplyHeaders(request.Header)
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUpstreamModels, err.Error())
	}
	defer response.Body.Close()
	limited := io.LimitReader(response.Body, maxUpstreamModelsBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUpstreamModels, err.Error())
	}
	if len(body) > maxUpstreamModelsBodyBytes {
		return nil, fmt.Errorf("%w: response too large", ErrUpstreamModels)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: status %d", ErrUpstreamModels, response.StatusCode)
	}
	return parseUpstreamModels(body, fields)
}

func parseUpstreamModels(body []byte, fields config.ModelListFields) (db.LLMModels, error) {
	var page upstreamModelsResponse
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", ErrUpstreamModels)
	}
	if page.rejected() {
		return nil, fmt.Errorf("%w: provider rejected the request", ErrUpstreamModels)
	}
	if page.Data == nil {
		return nil, fmt.Errorf("%w: response is missing data", ErrUpstreamModels)
	}
	models := make(db.LLMModels, 0, len(page.Data))
	seen := make(map[string]bool, len(page.Data))
	for _, raw := range page.Data {
		var item upstreamModel
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("%w: invalid model", ErrUpstreamModels)
		}
		if item.ID == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		model := db.LLMModel{ID: item.ID}
		if fields != (config.ModelListFields{}) {
			readUpstreamCapabilities(raw, fields, &model)
		}
		models = append(models, model)
	}
	return models, nil
}

func readUpstreamCapabilities(raw json.RawMessage, fields config.ModelListFields, model *db.LLMModel) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return
	}
	model.ContextWindow = upstreamTokenLimit(object, fields.ContextWindow)
	model.MaxOutputTokens = upstreamTokenLimit(object, fields.MaxOutputTokens)
	if model.ContextWindow != nil && model.MaxOutputTokens != nil && *model.MaxOutputTokens >= *model.ContextWindow {
		model.MaxOutputTokens = nil
	}
	var modalities []string
	if err := json.Unmarshal(upstreamField(object, fields.InputModalities), &modalities); err != nil {
		return
	}
	for _, modality := range modalities {
		if (modality == "text" || modality == "image") && !slices.Contains(model.InputModalities, modality) {
			model.InputModalities = append(model.InputModalities, modality)
		}
	}
}

func upstreamTokenLimit(object map[string]json.RawMessage, path string) *int {
	var tokens int
	if err := json.Unmarshal(upstreamField(object, path), &tokens); err == nil && validModelTokenLimit(tokens) {
		return &tokens
	}
	return nil
}

func upstreamField(object map[string]json.RawMessage, path string) json.RawMessage {
	if path == "" {
		return nil
	}
	field, rest, nested := strings.Cut(path, ".")
	for nested {
		var child map[string]json.RawMessage
		if err := json.Unmarshal(object[field], &child); err != nil {
			return nil
		}
		object = child
		field, rest, nested = strings.Cut(rest, ".")
	}
	return object[field]
}

func MergeModels(existing, incoming db.LLMModels, limit int) db.LLMModels {
	if limit < 1 {
		return nil
	}
	size := min(limit, len(existing)+len(incoming))
	models := make(db.LLMModels, 0, size)
	positions := make(map[string]int, size)
	for _, model := range existing {
		if position, saved := positions[model.ID]; saved {
			models[position] = model
		} else if model.ID != "" && len(models) < limit {
			positions[model.ID] = len(models)
			models = append(models, model)
		}
	}
	for _, model := range incoming {
		if len(models) == limit {
			break
		}
		if _, saved := positions[model.ID]; !saved && model.ID != "" {
			positions[model.ID] = len(models)
			models = append(models, model)
		}
	}
	return models
}

func (page upstreamModelsResponse) rejected() bool {
	if page.Success != nil && !*page.Success {
		return true
	}
	if len(page.Error) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(string(page.Error))
	return trimmed != "" && trimmed != "null" && trimmed != `""`
}
