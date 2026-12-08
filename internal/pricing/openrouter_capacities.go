package pricing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"iter"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type ModelCapacity struct {
	ModelID         string `json:"model_id"`
	Endpoint        string `json:"endpoint"`
	ContextWindow   int    `json:"context_window"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	inputs          modelInputs
}

type modelInputs struct {
	Text  bool `json:"text,omitzero"`
	Image bool `json:"image,omitzero"`
}

func (c ModelCapacity) InputModalities() []string {
	var modalities []string
	if c.inputs.Text {
		modalities = append(modalities, "text")
	}
	if c.inputs.Image {
		modalities = append(modalities, "image")
	}
	return modalities
}

type openRouterEndpoint struct {
	Tag                 string   `json:"tag"`
	Status              int      `json:"status"`
	Uptime              float64  `json:"uptime_last_30m"`
	ContextLength       int      `json:"context_length"`
	MaxCompletionTokens int      `json:"max_completion_tokens"`
	SupportedParameters []string `json:"supported_parameters"`
}

type CapacitySnapshot struct {
	models map[string]ModelCapacity
}

func NewCapacitySnapshot(models map[string]ModelCapacity) CapacitySnapshot {
	return CapacitySnapshot{models: maps.Clone(models)}
}

func (v CapacitySnapshot) Lookup(id string) (ModelCapacity, bool) {
	model, ok := v.models[id]
	return model, ok
}

func (v CapacitySnapshot) IDs() iter.Seq[string] {
	return maps.Keys(v.models)
}

func (s *Store) NarrowsCapacities() CapacitySnapshot {
	return s.current.Load().narrowsCapacities
}

func (s *snapshot) indexNarrowsCapacities() {
	narrows := s.indexes["narrows"]
	openRouter := s.indexes["openrouter"]
	inputs := s.file.Sources["openrouter"].ModelInputs
	s.narrowsTargets = make(map[string]string, len(narrows))
	result := make(map[string]ModelCapacity, len(narrows))
	for id := range narrows {
		model, matched := openRouter[id]
		if !matched {
			continue
		}
		modelID := model.SourceModel
		s.narrowsTargets[id] = modelID
		capacity := s.file.NarrowsModelCapacities[id]
		if capacity.ModelID != modelID || !validEndpointCapacity(capacity.ContextWindow, capacity.MaxOutputTokens) {
			capacity = ModelCapacity{ModelID: modelID}
		}
		capacity.inputs = inputs[modelID]
		if capacity.ContextWindow != 0 || capacity.inputs != (modelInputs{}) {
			result[id] = capacity
		}
	}
	s.narrowsCapacities = CapacitySnapshot{models: result}
}

func (s *Store) notifyCapacityRefresh() {
	select {
	case s.capacityUpdates <- struct{}{}:
	default:
	}
}

func (s *Store) refreshNarrowsCapacityLoop(ctx context.Context) {
	client := catalogHTTPClient()
	var lastTargets map[string]string
	var lastOpenRouterRefresh time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.capacityUpdates:
		}
		current := s.current.Load()
		fetchedAt := current.file.Sources["openrouter"].FetchedAt
		if fetchedAt.IsZero() || current.file.Sources["narrows"].FetchedAt.IsZero() {
			continue
		}
		targets := current.narrowsTargets
		if fetchedAt.Equal(lastOpenRouterRefresh) && maps.Equal(targets, lastTargets) {
			continue
		}
		if err := s.refreshNarrowsCapacities(ctx, client, endpoint, targets); err != nil {
			if ctx.Err() == nil {
				s.logger.WarnContext(ctx, "refresh Narrows model capacities failed", "error", err)
			}
			continue
		}
		lastOpenRouterRefresh, lastTargets = fetchedAt, targets
	}
}

func (s *Store) refreshNarrowsCapacities(ctx context.Context, client *http.Client, modelsURL string, targets map[string]string) error {
	previous := s.current.Load().file.NarrowsModelCapacities
	next := make(map[string]ModelCapacity, len(targets))
	for id, modelID := range targets {
		if value, ok := previous[id]; ok && value.ModelID == modelID {
			next[id] = value
		}
	}
	pending := targets
	var failed int
	for _, delay := range []time.Duration{0, time.Second, 2 * time.Second} {
		if len(pending) == 0 || !wait(ctx, delay) {
			break
		}
		retry := make(map[string]string)
		for _, id := range slices.Sorted(maps.Keys(pending)) {
			modelID := pending[id]
			capacity, err := fetchOpenRouterCapacity(ctx, client, modelsURL, modelID)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				next[id] = capacity
			} else if retryableCapacityError(err) {
				retry[id] = modelID
			} else {
				failed++
			}
		}
		if err := s.publishNarrowsCapacities(next); err != nil {
			return err
		}
		pending = retry
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(targets) == 0 {
		return s.publishNarrowsCapacities(next)
	}
	if failed += len(pending); failed > 0 {
		s.logger.WarnContext(ctx, "some Narrows model capacities could not be refreshed", "failures", failed, "model_count", len(targets))
	}
	return nil
}

func retryableCapacityError(err error) bool {
	if status, ok := errors.AsType[catalogHTTPStatus](err); ok {
		return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500 && status < 600
	}
	_, network := errors.AsType[net.Error](err)
	return network || errors.Is(err, io.ErrUnexpectedEOF)
}

func (s *Store) publishNarrowsCapacities(next map[string]ModelCapacity) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	file := s.current.Load().file
	if maps.Equal(file.NarrowsModelCapacities, next) {
		return nil
	}
	file.NarrowsModelCapacities = next
	return s.publish(file)
}

func fetchOpenRouterCapacity(ctx context.Context, client *http.Client, modelsURL, modelID string) (ModelCapacity, error) {
	author, slug, ok := strings.Cut(modelID, "/")
	if !ok || author == "" || slug == "" {
		return ModelCapacity{}, errors.New("OpenRouter 模型 ID 无效")
	}
	body, err := fetchCatalog(ctx, client, modelsURL+"/"+url.PathEscape(author)+"/"+url.PathEscape(slug)+"/endpoints")
	if err != nil {
		return ModelCapacity{}, err
	}
	var response struct {
		Data struct {
			ID        string               `json:"id"`
			Endpoints []openRouterEndpoint `json:"endpoints"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return ModelCapacity{}, err
	}
	if response.Data.ID != modelID {
		return ModelCapacity{}, errors.New("OpenRouter 端点模型 ID 不匹配")
	}
	selected := selectCapacityEndpoint(author, response.Data.Endpoints)
	if selected.Tag == "" {
		return ModelCapacity{}, errors.New("OpenRouter 没有可用的模型容量")
	}
	return ModelCapacity{ModelID: modelID, Endpoint: selected.Tag, ContextWindow: selected.ContextLength, MaxOutputTokens: selected.MaxCompletionTokens}, nil
}

func selectCapacityEndpoint(author string, endpoints []openRouterEndpoint) openRouterEndpoint {
	var selected openRouterEndpoint
	var selectedOfficial bool
	for _, candidate := range endpoints {
		if candidate.Tag == "" || !validEndpointCapacity(candidate.ContextLength, candidate.MaxCompletionTokens) {
			continue
		}
		provider, _, _ := strings.Cut(candidate.Tag, "/")
		official := provider == author
		if !official && (candidate.Status < 0 || candidate.Uptime < 90 || !slices.Contains(candidate.SupportedParameters, "tools")) {
			continue
		}
		if selected.Tag == "" || official && !selectedOfficial || official == selectedOfficial && betterCapacityEndpoint(candidate, selected) {
			selected, selectedOfficial = candidate, official
		}
	}
	return selected
}

func validEndpointCapacity(window, output int) bool {
	return window <= 9007199254740991 && output > 0 && window > output && window-output > 65536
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
