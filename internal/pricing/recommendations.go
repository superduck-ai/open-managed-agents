package pricing

import (
	"context"
	"encoding/json/v2"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type ModelRecommendation struct {
	ContextWindow   int  `json:"context_window,omitzero"`
	MaxOutputTokens int  `json:"max_output_tokens,omitzero"`
	Text            bool `json:"text,omitzero"`
	Image           bool `json:"image,omitzero"`
}

type Recommendations struct {
	models map[string]ModelRecommendation
	ids    []string
}

func (s *Store) Recommendations() Recommendations {
	if s == nil {
		return Recommendations{}
	}
	return s.current.Load().recommendations
}

func (r Recommendations) Lookup(id string) (ModelRecommendation, bool) {
	m, ok := r.models[id]
	return m, ok
}

func (r Recommendations) IDs() iter.Seq[string] { return slices.Values(r.ids) }

func catalogRecommendations(entries []CatalogPrice, previous map[string]ModelRecommendation) map[string]ModelRecommendation {
	next := make(map[string]ModelRecommendation, len(entries))
	for _, entry := range entries {
		m := previous[entry.Model]
		m.Text, m.Image = entry.inputs.Text, entry.inputs.Image
		if m != (ModelRecommendation{}) {
			next[entry.Model] = m
		}
	}
	return next
}

func indexRecommendations(s *snapshot) Recommendations {
	catalog := s.file.Sources["openrouter"].Recommendations
	models := make(map[string]ModelRecommendation, len(catalog))
	ids := make([]string, 0, len(catalog))
	for id, price := range s.indexes["openrouter"] {
		m := catalog[price.SourceModel]
		if !validEndpointCapacity(m.ContextWindow, m.MaxOutputTokens) {
			m.ContextWindow, m.MaxOutputTokens = 0, 0
		}
		if m == (ModelRecommendation{}) {
			continue
		}
		models[id] = m
		if id == price.SourceModel {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return Recommendations{models: models, ids: ids}
}

func (s *Store) refreshRecommendations(ctx context.Context, client *http.Client, modelsURL string, catalog sourceSnapshot) {
	batch, cancel := context.WithTimeout(ctx, min(5*time.Minute, s.config.RefreshInterval))
	defer cancel()
	all := slices.Sorted(maps.Keys(catalog.Models))
	if len(all) == 0 {
		return
	}
	start := s.recommendationStart % len(all)
	ids := slices.Concat(all[start:], all[:start])
	results := make([]openRouterEndpoint, len(ids))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for i := range jobs {
				results[i] = fetchEndpoint(batch, client, modelsURL, ids[i])
			}
		})
	}
	sent := 0
	for i := range ids {
		if batch.Err() != nil {
			break
		}
		jobs <- i
		sent++
	}
	close(jobs)
	workers.Wait()
	s.recommendationStart = (start + sent) % len(all)
	if ctx.Err() != nil {
		return
	}
	next := make(map[string]ModelRecommendation, len(all))
	maps.Copy(next, catalog.Recommendations)
	selected := 0
	for i, e := range results {
		if e.Tag == "" {
			continue
		}
		m := next[ids[i]]
		m.ContextWindow, m.MaxOutputTokens = e.ContextLength, e.MaxCompletionTokens
		next[ids[i]] = m
		selected++
	}
	s.logger.InfoContext(ctx, "refreshed OpenRouter model recommendations", "selected", selected, "model_count", len(all))
	if maps.Equal(catalog.Recommendations, next) {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	file := s.current.Load().file
	if file.Sources["openrouter"].FetchedAt != catalog.FetchedAt {
		return
	}
	catalog.Recommendations = next
	if err := s.publish(file, "openrouter", catalog); err != nil {
		s.logger.WarnContext(ctx, "save OpenRouter model recommendations failed", "error", err)
	}
}

type openRouterEndpoint struct {
	Tag                 string   `json:"tag"`
	Status              int      `json:"status"`
	Uptime              float64  `json:"uptime_last_30m"`
	ContextLength       int      `json:"context_length"`
	MaxCompletionTokens int      `json:"max_completion_tokens"`
	SupportedParameters []string `json:"supported_parameters"`
}

func fetchEndpoint(ctx context.Context, client *http.Client, modelsURL, id string) openRouterEndpoint {
	author, slug, ok := strings.Cut(id, "/")
	if !ok || author == "" || slug == "" || strings.HasPrefix(author, "~") || strings.Contains(slug, "/") || author == "." || author == ".." || slug == "." || slug == ".." {
		return openRouterEndpoint{}
	}
	body, err := fetchCatalog(ctx, client, modelsURL+"/"+url.PathEscape(author)+"/"+url.PathEscape(slug)+"/endpoints")
	if err != nil {
		return openRouterEndpoint{}
	}
	var response struct {
		Data struct {
			ID        string               `json:"id"`
			Endpoints []openRouterEndpoint `json:"endpoints"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil || response.Data.ID != id {
		return openRouterEndpoint{}
	}
	return selectCapacityEndpoint(author, response.Data.Endpoints)
}

func selectCapacityEndpoint(author string, endpoints []openRouterEndpoint) openRouterEndpoint {
	var selected openRouterEndpoint
	var selectedOfficial bool
	for _, candidate := range endpoints {
		if candidate.Tag == "" || candidate.Status < 0 || !validEndpointCapacity(candidate.ContextLength, candidate.MaxCompletionTokens) {
			continue
		}
		provider, _, _ := strings.Cut(candidate.Tag, "/")
		official := provider == author
		if !official && (candidate.Uptime < 90 || !slices.Contains(candidate.SupportedParameters, "tools")) {
			continue
		}
		if selected.Tag == "" || official && !selectedOfficial || official == selectedOfficial && betterCapacityEndpoint(candidate, selected) {
			selected, selectedOfficial = candidate, official
		}
	}
	return selected
}

func validEndpointCapacity(window, output int) bool {
	return window > 0 && window <= 9007199254740991 && output > 0 && output <= 9007199254740991
}

func betterCapacityEndpoint(candidate, selected openRouterEndpoint) bool {
	if candidate.ContextLength != selected.ContextLength {
		return candidate.ContextLength > selected.ContextLength
	}
	if candidate.Uptime != selected.Uptime {
		return candidate.Uptime > selected.Uptime
	}
	return candidate.MaxCompletionTokens < selected.MaxCompletionTokens
}
