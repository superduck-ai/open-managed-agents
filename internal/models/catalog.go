package models

import (
	"cmp"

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
			modelID := llmproviders.QualifiedModelID(provider.Slug, model.ID)
			models = append(models, modelResponse{
				Type:        "model",
				ID:          modelID,
				DisplayName: cmp.Or(model.Name, modelID),
				CreatedAt:   unknownModelCreatedAt,
				APIBackend:  provider.APIBackend,
				OMAEffort:   llmproviders.ResolveModelEffortFromSnapshot(model.ID, provider.APIBackend, snapshot),
			})
		}
	}
	return models
}

func newModelResponse(selected llmproviders.CatalogModel, capabilities modelcaps.Snapshot) modelResponse {
	modelID := selected.QualifiedModelID()
	name := modelID
	for _, model := range selected.Provider.Models {
		if model.ID == selected.UpstreamModelID {
			name = cmp.Or(model.Name, modelID)
			break
		}
	}
	return modelResponse{
		Type:        "model",
		ID:          modelID,
		DisplayName: name,
		CreatedAt:   unknownModelCreatedAt,
		APIBackend:  selected.Provider.APIBackend,
		OMAEffort:   llmproviders.ResolveModelEffortFromSnapshot(selected.UpstreamModelID, selected.Provider.APIBackend, capabilities),
	}
}
