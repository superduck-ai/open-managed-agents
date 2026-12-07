package modelcaps

import (
	"net/url"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

const NarrowsHost = "narrows-gateway.test.seewo.com"

type ProviderView struct {
	configured map[string]Capabilities
	fallback   pricing.CapacitySnapshot
}

func (s *Store) UseNarrowsCapacities(load func() pricing.CapacitySnapshot) {
	s.narrowsCapacities = load
}

func (s *Store) ForProvider(baseURL string) ProviderView {
	provider, err := url.Parse(baseURL)
	return s.providerView(err == nil && provider.Scheme == "https" && strings.EqualFold(provider.Hostname(), NarrowsHost))
}

func (s *Store) providerView(narrows bool) ProviderView {
	if s == nil {
		return ProviderView{}
	}
	view := ProviderView{configured: s.current.Load().index}
	if narrows && s.narrowsCapacities != nil {
		view.fallback = s.narrowsCapacities()
	}
	return view
}

func (view ProviderView) Lookup(modelID string) (Capabilities, bool) {
	configured, exists := view.configured[modelID]
	result := configured.clone()
	if capacity, ok := view.fallback.Lookup(modelID); ok {
		if result.ContextWindow == nil && result.MaxOutputTokens == nil && capacity.ContextWindow != 0 {
			result.ContextWindow = new(capacity.ContextWindow)
			result.MaxOutputTokens = new(capacity.MaxOutputTokens)
		}
		if result.InputModalities == nil {
			result.InputModalities = capacity.InputModalities()
		}
		return result, true
	}
	return result, exists
}

func (s *Store) NarrowsModels() []Model {
	view := s.providerView(true)
	ids := slices.Sorted(view.fallback.IDs())
	models := make([]Model, 0, len(ids))
	for _, id := range ids {
		capacity, _ := view.Lookup(id)
		models = append(models, Model{ID: id, Capabilities: capacity})
	}
	return models
}
