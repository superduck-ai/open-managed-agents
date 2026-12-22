package llmproviders

import (
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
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
	Data    []upstreamModel `json:"data"`
	Success *bool           `json:"success"`
	Error   json.RawMessage `json:"error"`
}

type upstreamModel struct {
	ID    string                     `json:"id"`
	Extra map[string]json.RawMessage `json:",embed"`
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
	parsed.Path += "/v1/models"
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
	if err := jsonv2.Unmarshal(body, &page, json.DefaultOptionsV1()); err != nil {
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
	for _, item := range page.Data {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		model := db.LLMModel{ID: item.ID}
		if fields != (config.ModelListFields{}) {
			readUpstreamCapabilities(item.Extra, fields, &model)
		}
		models = append(models, model)
	}
	return models, nil
}

func readUpstreamCapabilities(object map[string]json.RawMessage, fields config.ModelListFields, model *db.LLMModel) {
	model.ContextWindow = upstreamTokenLimit(object, fields.ContextWindow)
	model.MaxOutputTokens = upstreamTokenLimit(object, fields.MaxOutputTokens)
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
		if position, saved := positions[model.ID]; saved {
			current := &models[position]
			current.ContextWindow = cmp.Or(current.ContextWindow, model.ContextWindow)
			current.MaxOutputTokens = cmp.Or(current.MaxOutputTokens, model.MaxOutputTokens)
			if current.InputModalities == nil {
				current.InputModalities = model.InputModalities
			}
		} else if model.ID != "" && len(models) < limit {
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
