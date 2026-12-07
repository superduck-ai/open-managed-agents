package platformapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

type llmModelCapabilitiesResponse struct {
	Models       []modelcaps.Model            `json:"models"`
	ModelsByHost map[string][]modelcaps.Model `json:"models_by_host,omitempty"`
}

func registerConsoleLLMModelCapabilities(r chi.Router, capabilities *modelcaps.Store) {
	r.Get("/llm_model_capabilities", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := visibleOrgUUID(w, r); !ok {
			return
		}
		response := llmModelCapabilitiesResponse{Models: capabilities.Models()}
		if models := capabilities.NarrowsModels(); len(models) != 0 {
			response.ModelsByHost = map[string][]modelcaps.Model{modelcaps.NarrowsHost: models}
		}
		writeJSON(w, http.StatusOK, response)
	})
}
