package platformapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

type llmModelCapabilitiesResponse struct {
	Models []modelcaps.Model `json:"models"`
}

func registerConsoleLLMModelCapabilities(r chi.Router, capabilities *modelcaps.Store) {
	r.Get("/llm_model_capabilities", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := visibleOrgUUID(w, r); !ok {
			return
		}
		writeJSON(w, http.StatusOK, llmModelCapabilitiesResponse{Models: capabilities.Models()})
	})
}
