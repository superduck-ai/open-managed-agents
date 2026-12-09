package llmproviders

import (
	"net/http"
	"slices"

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
	APIBackend string   `json:"api_backend"`
	Efforts    []string `json:"efforts,omitempty"`
}

func (c Catalog) RuntimeModels(capabilities *modelcaps.Store) (map[string]RuntimeModel, error) {
	for _, provider := range c.providers {
		if !ValidBackend(provider.APIBackend) {
			return nil, ErrBackendMismatch
		}
	}
	ids := c.ModelIDs()
	for _, id := range slices.Clone(ids) {
		if selected, err := c.Lookup(id); err == nil {
			ids = append(ids, selected.UpstreamModelID)
		}
	}
	models := make(map[string]RuntimeModel)
	resolved := make(map[[2]string]RuntimeModel)
	for _, id := range ids {
		selected, err := c.Lookup(id)
		if err != nil {
			continue
		}
		key := [2]string{selected.Provider.Slug, selected.UpstreamModelID}
		runtime, ok := resolved[key]
		if !ok {
			index := slices.IndexFunc(selected.Provider.Models, func(model db.LLMModel) bool { return model.ID == selected.UpstreamModelID })
			model := withCatalogCapabilities(selected.Provider.Models[index], capabilities)
			runtime = RuntimeModel{LLMModel: model, APIBackend: selected.Provider.APIBackend, Efforts: catalogEfforts(capabilities, selected.UpstreamModelID, selected.Provider.APIBackend)}
			resolved[key] = runtime
		}
		models[id] = runtime
	}
	return models, nil
}

func withCatalogCapabilities(model db.LLMModel, capabilities *modelcaps.Store) db.LLMModel {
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

func catalogEfforts(capabilities *modelcaps.Store, modelID, backend string) []string {
	recommended, ok := capabilities.Lookup(modelID)
	if !ok {
		return nil
	}
	efforts := recommended.EffortsFor(backend)
	if len(efforts) == 0 {
		return nil
	}
	return efforts
}
