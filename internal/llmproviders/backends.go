package llmproviders

import (
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
)

const (
	Messages        = "messages"
	ChatCompletions = "chat_completions"
	Responses       = "responses"
)

func ValidBackend(backend string) bool {
	return backend == Messages || backend == ChatCompletions || backend == Responses
}

func (u Upstream) RequireBackend(backend string) error {
	actual := u.APIBackend
	if actual == "" {
		actual = Messages
	}
	if actual != backend {
		return ErrBackendMismatch
	}
	return nil
}

func (u Upstream) ApplyHeaders(headers http.Header) {
	headers.Del("Anthropic-Version")
	headers.Del("Anthropic-Beta")
	headers.Del("X-Api-Key")
	headers.Set("Authorization", "Bearer "+u.APIKey)
	if u.APIBackend == "" || u.APIBackend == Messages {
		ApplyAPIKey(headers, u.APIKey)
		headers.Set("Anthropic-Version", anthropicVersion)
	}
}

type RuntimeModel struct {
	db.LLMModel
	APIBackend string `json:"api_backend"`
}

func (c Catalog) RuntimeModels(capabilities *modelcaps.Store) (map[string]RuntimeModel, error) {
	count := 0
	for _, provider := range c.providers {
		if !ValidBackend(provider.APIBackend) {
			return nil, ErrBackendMismatch
		}
		count += len(provider.Models)
	}
	models := make(map[string]RuntimeModel, 2*count)
	aliases := make(map[string]string, count)
	views := make(map[string]modelcaps.ProviderView)
	for _, provider := range c.providers {
		if len(provider.Models) == 0 {
			continue
		}
		view, ok := views[provider.BaseURL]
		if !ok {
			view = capabilities.ForProvider(provider.BaseURL)
			views[provider.BaseURL] = view
		}
		seen := make(map[string]bool, len(provider.Models))
		for _, model := range provider.Models {
			if model.ID == "" || seen[model.ID] {
				continue
			}
			seen[model.ID] = true
			runtime := RuntimeModel{LLMModel: withCatalogCapabilities(model, view), APIBackend: provider.APIBackend}
			qualified := QualifiedModelID(provider.Slug, model.ID)
			if _, exists := models[qualified]; !exists {
				models[qualified] = runtime
			}
			if _, exists := aliases[model.ID]; exists {
				aliases[model.ID] = ""
			} else {
				aliases[model.ID] = qualified
			}
		}
	}
	for id, ref := range aliases {
		if _, qualified := models[id]; !qualified && ref != "" {
			models[id] = models[ref]
		}
	}
	return models, nil
}

func withCatalogCapabilities(model db.LLMModel, capabilities modelcaps.ProviderView) db.LLMModel {
	recommended, ok := capabilities.Lookup(model.ID)
	if !ok {
		return model
	}
	if model.ContextWindow == nil && model.MaxOutputTokens == nil {
		model.ContextWindow = recommended.ContextWindow
		model.MaxOutputTokens = recommended.MaxOutputTokens
	}
	if model.InputModalities == nil {
		model.InputModalities = recommended.InputModalities
	}
	return model
}
