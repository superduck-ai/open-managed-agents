package models

import (
	"cmp"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

const unknownModelCreatedAt = "1970-01-01T00:00:00Z"

type modelResponse struct {
	Type           string                        `json:"type"`
	ID             string                        `json:"id"`
	DisplayName    string                        `json:"display_name"`
	CreatedAt      string                        `json:"created_at"`
	APIBackend     string                        `json:"api_backend"`
	MaxInputTokens *int                          `json:"max_input_tokens"`
	MaxTokens      *int                          `json:"max_tokens"`
	Capabilities   *struct{}                     `json:"capabilities"`
	OMAEffort      llmproviders.EffortResolution `json:"oma_effort"`
}

func modelResponses(catalog llmproviders.Catalog, capabilities *modelcaps.Store) []modelResponse {
	snapshot := capabilities.Snapshot()
	providers := catalog.Providers()
	total := 0
	for _, provider := range providers {
		total += len(provider.Models)
	}
	models := make([]modelResponse, 0, total)
	for _, provider := range providers {
		for _, model := range provider.Models {
			models = append(models, buildModelResponse(provider.Slug, provider.APIBackend, model, snapshot))
		}
	}
	return models
}

func newModelResponse(selected llmproviders.CatalogModel, capabilities modelcaps.Snapshot) modelResponse {
	model := db.LLMModel{ID: selected.UpstreamModelID}
	for _, candidate := range selected.Provider.Models {
		if candidate.ID == selected.UpstreamModelID {
			model = candidate
			break
		}
	}
	return buildModelResponse(selected.Provider.Slug, selected.Provider.APIBackend, model, capabilities)
}

func buildModelResponse(providerSlug, apiBackend string, model db.LLMModel, capabilities modelcaps.Snapshot) modelResponse {
	modelID := llmproviders.QualifiedModelID(providerSlug, model.ID)
	return modelResponse{
		Type:        "model",
		ID:          modelID,
		DisplayName: cmp.Or(model.Name, modelID),
		CreatedAt:   unknownModelCreatedAt,
		APIBackend:  apiBackend,
		OMAEffort:   llmproviders.ResolveModelEffortFromSnapshot(model.ID, apiBackend, capabilities),
	}
}
