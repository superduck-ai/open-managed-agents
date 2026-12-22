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

type modelInputs struct {
	Text  bool `json:"text,omitzero"`
	Image bool `json:"image,omitzero"`
}

type ModelRecommendation struct {
	ContextWindow   int  `json:"context_window,omitzero"`
	MaxOutputTokens int  `json:"max_output_tokens,omitzero"`
	Text            bool `json:"text,omitzero"`
	Image           bool `json:"image,omitzero"`
}

type Recommendations struct {
	source *snapshot
}

func (s *Store) Recommendations() Recommendations {
	if s == nil {
		return Recommendations{}
	}
	return Recommendations{source: s.current.Load()}
}

func (r Recommendations) Lookup(id string) (ModelRecommendation, bool) {
	if r.source == nil {
		return ModelRecommendation{}, false
	}
	key := r.source.indexes["openrouter"][id].SourceModel
	if key == "" {
		return ModelRecommendation{}, false
	}
	catalog := r.source.file.Sources["openrouter"]
	m := catalog.Recommendations[key]
	if inputs, ok := catalog.Inputs[key]; ok {
		m.Text, m.Image = inputs.Text, inputs.Image
	}
	return m, m != (ModelRecommendation{})
}

func (r Recommendations) IDs() iter.Seq[string] {
	return func(yield func(string) bool) {
		if r.source == nil {
			return
		}
		for id, price := range r.source.indexes["openrouter"] {
			if id != price.SourceModel {
				continue
			}
			if _, ok := r.Lookup(id); ok && !yield(id) {
				return
			}
		}
	}
}

type capacityDemand struct {
	mu         sync.Mutex
	generation time.Time
	requested  map[string]bool
	pending    []string
	wake       chan struct{}
}

func (s *Store) RequestCapacity(modelID string) {
	if s == nil || s.config.ReadOnly {
		return
	}
	d := &s.demand
	d.mu.Lock()
	defer d.mu.Unlock()
	current := s.current.Load()
	id := current.indexes["openrouter"][modelID].SourceModel
	if id == "" {
		return
	}
	generation := current.file.Sources["openrouter"].FetchedAt
	if generation != d.generation {
		d.generation = generation
		d.requested = make(map[string]bool)
		d.pending = nil
	}
	if d.requested[id] {
		return
	}
	d.requested[id] = true
	d.pending = append(d.pending, id)
	d.signal()
}

func (d *capacityDemand) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (s *Store) runCapacityRefresh(ctx context.Context, client *http.Client, modelsURL string) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.demand.wake:
			s.refreshRecommendations(ctx, client, modelsURL)
		}
	}
}

func (s *Store) refreshRecommendations(ctx context.Context, client *http.Client, modelsURL string) {
	d := &s.demand
	d.mu.Lock()
	count := min(64, len(d.pending))
	ids := d.pending[:count]
	d.pending = d.pending[count:]
	if len(d.pending) > 0 {
		d.signal()
	}
	catalog := s.current.Load().file.Sources["openrouter"]
	current := catalog.FetchedAt == d.generation
	d.mu.Unlock()
	if len(ids) == 0 || !current {
		return
	}
	batch, cancel := context.WithTimeout(ctx, min(5*time.Minute, s.config.RefreshInterval))
	defer cancel()

	results := make([]openRouterEndpoint, len(ids))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(4, len(ids)) {
		workers.Go(func() {
			for i := range jobs {
				results[i] = fetchEndpoint(batch, client, modelsURL, ids[i])
			}
		})
	}
	for i := range ids {
		if batch.Err() != nil {
			break
		}
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	if ctx.Err() != nil {
		return
	}
	next := make(map[string]ModelRecommendation, len(catalog.Recommendations)+len(ids))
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
	s.logger.InfoContext(ctx, "refreshed OpenRouter model recommendations", "selected", selected, "model_count", len(ids))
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
