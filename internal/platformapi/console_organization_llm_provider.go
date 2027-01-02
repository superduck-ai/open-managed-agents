package platformapi

import (
	"errors"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
)

func getConsoleOrganizationLLMProvider(database *db.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, actor, ok := llmProviderScope(w, r, database)
		if !ok {
			return
		}
		provider, err := database.GetOrganizationLLMProvider(r.Context(), orgUUID)
		if errors.Is(err, db.ErrNotFound) {
			writeLLMProviderError(w, http.StatusNotFound, llmProviderCodeNotFound, "LLM provider not found")
			return
		}
		if err != nil {
			internalError(w, "failed to load LLM provider")
			return
		}
		writeJSON(w, http.StatusOK, formatLLMProvider(provider, actor))
	}
}

func putConsoleOrganizationLLMProvider(database *db.DB, secretService *secrets.Service, capabilities *modelcaps.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, actor, ok := llmProviderScope(w, r, database)
		if !ok {
			return
		}
		current, err := database.GetOrganizationLLMProvider(r.Context(), orgUUID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			internalError(w, "failed to load LLM provider")
			return
		}
		if err == nil && !authorizeLLMProviderManagement(w, actor, current) {
			return
		}
		body, ok := decodeLLMProviderRequest(w, r)
		if !ok {
			return
		}
		if body.Slug != nil && strings.TrimSpace(*body.Slug) != "" && strings.TrimSpace(*body.Slug) != llmproviders.OrganizationSlug {
			writeLLMProviderError(w, http.StatusBadRequest, llmProviderCodeSlugImmutable, "organization provider slug must be organization")
			return
		}
		name, baseURL, models, ok := validateLLMProviderInput(w, body, llmproviders.OrganizationSlug)
		if !ok {
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			createConsoleOrganizationLLMProvider(w, r, database, secretService, orgUUID, actor, body, name, baseURL, models, capabilities)
			return
		}
		updateConsoleOrganizationLLMProvider(w, r, database, secretService, current, actor, body, name, baseURL, models, capabilities)
	}
}

func createConsoleOrganizationLLMProvider(
	w http.ResponseWriter,
	r *http.Request,
	database *db.DB,
	secretService *secrets.Service,
	orgUUID string,
	actor consoleLLMProviderActor,
	body llmProviderRequest,
	name, baseURL string,
	models db.LLMModels,
	capabilities *modelcaps.Store,
) {
	if !authorizeLLMProviderCreation(w, actor) {
		return
	}
	if body.APIKey == nil || strings.TrimSpace(*body.APIKey) == "" {
		writeLLMProviderError(w, http.StatusBadRequest, llmProviderCodeAPIKeyRequired, "api_key is required")
		return
	}
	apiKey := strings.TrimSpace(*body.APIKey)
	externalID, err := ids.New("llmprov_")
	if err != nil {
		internalError(w, "failed to create LLM provider")
		return
	}
	now := time.Now().UTC()
	provider := db.LLMProvider{
		UUID:                 uuid.New().String(),
		ExternalID:           externalID,
		OrganizationUUID:     orgUUID,
		CreatedByAccountUUID: actor.accountUUID,
		Name:                 name,
		Slug:                 llmproviders.OrganizationSlug,
		APIBackend:           llmProviderBackend(body.APIBackend, llmproviders.Messages),
		BaseURL:              baseURL,
		APIKeyLast4:          lastFour(apiKey),
		Models:               llmproviders.ApplyNewModelDefaults(models, nil, capabilities),
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if !sealLLMProviderAPIKey(w, r, secretService, &provider, apiKey) {
		return
	}
	created, err := database.CreateLLMProvider(r.Context(), provider)
	if errors.Is(err, db.ErrLLMProviderSlugConflict) {
		writeLLMProviderError(w, http.StatusConflict, llmProviderCodeOrganizationExists, "organization default provider already exists")
		return
	}
	if err != nil {
		internalError(w, "failed to create LLM provider")
		return
	}
	writeJSON(w, http.StatusCreated, formatLLMProvider(created, actor))
}

func updateConsoleOrganizationLLMProvider(
	w http.ResponseWriter,
	r *http.Request,
	database *db.DB,
	secretService *secrets.Service,
	current db.LLMProvider,
	actor consoleLLMProviderActor,
	body llmProviderRequest,
	name, baseURL string,
	models db.LLMModels,
	capabilities *modelcaps.Store,
) {
	current.APIBackend = llmProviderBackend(body.APIBackend, current.APIBackend)
	current.Name = name
	current.BaseURL = baseURL
	if body.Models == nil {
		models = current.Models.WithIDs(body.ModelIDs)
	}
	current.Models = llmproviders.ApplyNewModelDefaults(models, current.Models, capabilities)
	current.UpdatedAt = time.Now().UTC()
	var previousEnvelope *secrets.Envelope
	if body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "" {
		previousEnvelope = current.SecretEnvelope
		apiKey := strings.TrimSpace(*body.APIKey)
		current.APIKeyLast4 = lastFour(apiKey)
		if !sealLLMProviderAPIKey(w, r, secretService, &current, apiKey) {
			return
		}
	}
	updated, err := database.UpdateLLMProvider(r.Context(), current)
	if errors.Is(err, db.ErrNotFound) {
		writeLLMProviderError(w, http.StatusNotFound, llmProviderCodeNotFound, "LLM provider not found")
		return
	}
	if err != nil {
		internalError(w, "failed to update LLM provider")
		return
	}
	if previousEnvelope != nil {
		secretService.Invalidate(*previousEnvelope)
	}
	writeJSON(w, http.StatusOK, formatLLMProvider(updated, actor))
}

func deleteConsoleOrganizationLLMProvider(database *db.DB, secretService *secrets.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, actor, ok := llmProviderScope(w, r, database)
		if !ok {
			return
		}
		provider, err := database.GetOrganizationLLMProvider(r.Context(), orgUUID)
		if errors.Is(err, db.ErrNotFound) {
			writeLLMProviderError(w, http.StatusNotFound, llmProviderCodeNotFound, "LLM provider not found")
			return
		}
		if err != nil {
			internalError(w, "failed to load LLM provider")
			return
		}
		if !authorizeLLMProviderManagement(w, actor, provider) {
			return
		}
		err = database.DeleteLLMProvider(r.Context(), orgUUID, provider.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			writeLLMProviderError(w, http.StatusNotFound, llmProviderCodeNotFound, "LLM provider not found")
			return
		}
		if err != nil {
			internalError(w, "failed to delete LLM provider")
			return
		}
		if provider.SecretEnvelope != nil {
			secretService.Invalidate(*provider.SecretEnvelope)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (discovery providerModelDiscovery) syncOrganization(database *db.DB, secretService *secrets.Service, persist bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, actor, ok := llmProviderScope(w, r, database)
		if !ok {
			return
		}
		provider, err := database.GetOrganizationLLMProvider(r.Context(), orgUUID)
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
