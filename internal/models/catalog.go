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
	modelIDs := catalog.ModelIDs()
	models := make([]modelResponse, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		selected, _ := catalog.Lookup(modelID)
		models = append(models, newModelResponse(selected, snapshot))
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
