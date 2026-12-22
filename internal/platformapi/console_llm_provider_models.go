package platformapi

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"

	"github.com/go-chi/chi/v5"
)

type previewLLMProviderModelsRequest struct {
	APIBackend *string `json:"api_backend"`
	BaseURL    string  `json:"base_url"`
	APIKey     string  `json:"api_key"`
}

type previewLLMProviderModelsResponse struct {
	Models   db.LLMModels `json:"models"`
	ModelIDs []string     `json:"model_ids"`
}

type providerModelDiscovery struct {
	client       *http.Client
	capabilities *modelcaps.Store
	settings     config.OptionalLLMProvidersConfig
}

func (discovery providerModelDiscovery) preview(database *db.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := llmProviderScope(w, r, database); !ok {
			return
		}
		discovery.previewProviderModels(w, r)
	}
}

func (discovery providerModelDiscovery) previewProviderModels(w http.ResponseWriter, r *http.Request) {
	body, err := readRequiredJSON[previewLLMProviderModelsRequest](r, true)
	if err != nil {
		writeLLMProviderError(w, http.StatusBadRequest, llmProviderCodeConfigurationInvalid, "request body must match LLM provider configuration")
		return
	}
	if body.APIBackend != nil && !llmproviders.ValidBackend(*body.APIBackend) {
		writeLLMProviderBackendError(w)
		return
	}
	apiKey := strings.TrimSpace(body.APIKey)
	if apiKey == "" {
		writeLLMProviderError(w, http.StatusBadRequest, llmProviderCodeAPIKeyRequired, "api_key is required")
		return
	}
	models, err := llmproviders.ListUpstreamModels(r.Context(), discovery.client, llmproviders.Upstream{
		APIBackend: llmProviderBackend(body.APIBackend, llmproviders.Messages),
		BaseURL:    body.BaseURL,
		APIKey:     apiKey,
	}, discovery.settings)
	if errors.Is(err, llmproviders.ErrInvalidBaseURL) || errors.Is(err, llmproviders.ErrUnsafeBaseURL) {
		writeLLMProviderBaseURLError(w, err)
		return
	}
	if err != nil {
		writeLLMProviderError(w, http.StatusBadGateway, llmProviderCodeUpstreamUnavailable, "failed to list models from provider")
		return
	}
	discovery.writePreview(w, models, nil)
}

func (discovery providerModelDiscovery) sync(database *db.DB, secretService *secrets.Service, persist bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, actor, ok := llmProviderScope(w, r, database)
		if !ok {
			return
		}
		provider, err := database.GetLLMProvider(
			r.Context(),
			orgUUID,
			strings.TrimSpace(chi.URLParam(r, "providerId")),
		)
		if errors.Is(err, db.ErrNotFound) {
			writeLLMProviderError(w, http.StatusNotFound, llmProviderCodeNotFound, "LLM provider not found")
			return
		}
		if err != nil {
			internalError(w, "failed to load LLM provider")
			return
		}
		discovery.syncProviderFromUpstream(w, r, database, secretService, provider, actor, persist)
	}
}

func (discovery providerModelDiscovery) syncProviderFromUpstream(w http.ResponseWriter, r *http.Request, database *db.DB, secretService *secrets.Service, provider db.LLMProvider, actor consoleLLMProviderActor, persist bool) {
	if !authorizeLLMProviderManagement(w, actor, provider) {
		return
	}
	if secretService == nil || provider.SecretEnvelope == nil {
		internalError(w, "LLM provider encryption is unavailable")
		return
	}
	plaintext, err := secretService.Open(r.Context(), llmproviders.SecretBinding(provider), *provider.SecretEnvelope)
	if err != nil {
		internalError(w, "failed to decrypt LLM provider API key")
		return
	}
	defer clear(plaintext)
	liveModels, err := llmproviders.ListUpstreamModels(r.Context(), discovery.client, llmproviders.Upstream{
		APIBackend: provider.APIBackend,
		BaseURL:    provider.BaseURL,
		APIKey:     string(plaintext),
	}, discovery.settings)
	if err != nil {
		writeLLMProviderError(w, http.StatusBadGateway, llmProviderCodeUpstreamUnavailable, "failed to list models from provider")
		return
	}
	if !persist {
		discovery.writePreview(w, liveModels, provider.Models)
		return
	}
	if !discovery.mergeProviderModels(&provider, liveModels) {
		writeJSON(w, http.StatusOK, formatLLMProvider(provider, actor))
		return
	}
	provider.UpdatedAt = time.Now().UTC()
	updated, err := database.UpdateLLMProvider(r.Context(), provider)
	if err != nil {
		internalError(w, "failed to update LLM provider")
		return
	}
	writeJSON(w, http.StatusOK, formatLLMProvider(updated, actor))
}

func (discovery providerModelDiscovery) mergeProviderModels(provider *db.LLMProvider, live db.LLMModels) bool {
	llmproviders.ApplyDiscoveredDefaults(live, provider.Models, maxLLMProviderModels-len(provider.Models), discovery.capabilities)
	merged := llmproviders.MergeModels(provider.Models, live, maxLLMProviderModels)
	if slices.EqualFunc(provider.Models, merged, func(a, b db.LLMModel) bool {
		return a.ID == b.ID && a.ContextWindow == b.ContextWindow && a.MaxOutputTokens == b.MaxOutputTokens &&
			slices.Equal(a.InputModalities, b.InputModalities)
	}) {
		return false
	}
	provider.Models = merged
	return true
}

func (discovery providerModelDiscovery) writePreview(w http.ResponseWriter, models, saved db.LLMModels) {
	if len(models) > maxLLMProviderModels && len(saved) > 0 {
		known := make(map[string]bool, len(saved))
		for _, model := range saved {
			known[model.ID] = true
		}
		matched := make(db.LLMModels, 0, maxLLMProviderModels)
		others := make(db.LLMModels, 0, maxLLMProviderModels)
		for _, model := range models {
			if known[model.ID] {
				matched = append(matched, model)
			} else if len(others) < maxLLMProviderModels {
				others = append(others, model)
			}
		}
		models = append(matched, others...)
	}
	models = models[:min(len(models), maxLLMProviderModels)]
	candidates := len(models)
	if len(saved) >= maxLLMProviderModels {
		candidates = 0
	}
	llmproviders.ApplyDiscoveredDefaults(models, saved, candidates, discovery.capabilities)
	writeJSON(w, http.StatusOK, previewLLMProviderModelsResponse{Models: models, ModelIDs: models.IDs()})
}
