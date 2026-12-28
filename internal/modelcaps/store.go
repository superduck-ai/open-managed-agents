package modelcaps

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

const (
	maxCatalogFileBytes = 1 << 20
	reloadInterval      = 10 * time.Second
)

type catalogSnapshot struct {
	models []Model
	index  map[string]Capabilities
}

type Snapshot struct {
	data   *catalogSnapshot
	prices *pricing.Store
}

type Store struct {
	prices  *pricing.Store
	path    string
	logger  *slog.Logger
	current atomic.Pointer[catalogSnapshot]
	mu      sync.Mutex
	digest  [sha256.Size]byte
}

func NewStore(path string, logger *slog.Logger) (*Store, error) {
	s := &Store{path: path, logger: logging.LoggerOrDefault(logger)}
	s.current.Store(newSnapshot(nil))
	if path == "" {
		return s, nil
	}
	if _, err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) UseOpenRouter(prices *pricing.Store) {
	s.prices = prices
}

func (s *Store) Snapshot() Snapshot {
	if s == nil {
		return Snapshot{}
	}
	return Snapshot{data: s.current.Load(), prices: s.prices}
}

func (s *Store) Lookup(modelID string) (Capabilities, bool) {
	if s == nil {
		return Capabilities{}, false
	}
	return s.current.Load().lookup(modelID, s.prices.Recommendations())
}

type Missing struct {
	Window bool
	Output bool
	Inputs bool
}

func (m Missing) needsCapacity(manual Capabilities) bool {
	return m.Window && manual.ContextWindow == nil || m.Output && manual.MaxOutputTokens == nil
}

func (s *Store) ForModel(id string, missing Missing) Capabilities {
	return s.Snapshot().ForModel(id, missing)
}

func (s Snapshot) ForModel(id string, missing Missing) Capabilities {
	if s.data == nil {
		return Capabilities{}
	}
	manual := s.data.index[id]
	if missing.needsCapacity(manual) {
		s.prices.RequestCapacity(id)
	} else if !missing.Inputs || manual.InputModalities != nil {
		return manual.clone()
	}
	c, _ := s.data.lookup(id, s.prices.Recommendations())
	return c
}

func (s Snapshot) EffortsFor(modelID, backend string) []string {
	if s.data == nil {
		return nil
	}
	capabilities, ok := s.data.index[modelID]
	if !ok {
		return nil
	}
	return slices.Clone(capabilities.EffortsFor(backend))
}

func (s *catalogSnapshot) lookup(id string, fallback pricing.Recommendations) (Capabilities, bool) {
	configured, ok := s.index[id]
	c := configured.clone()
	m, found := fallback.Lookup(id)
	if !found {
		return c, ok
	}
	if m.ContextWindow > 0 {
		if c.ContextWindow == nil {
			c.ContextWindow = new(m.ContextWindow)
			c.MaxOutputTokens = new(m.MaxOutputTokens)
		} else if c.MaxOutputTokens == nil && m.MaxOutputTokens < *c.ContextWindow {
			c.MaxOutputTokens = new(m.MaxOutputTokens)
		}
	}
	if c.InputModalities == nil {
		if m.Text {
			c.InputModalities = append(c.InputModalities, "text")
		}
		if m.Image {
			c.InputModalities = append(c.InputModalities, "image")
		}
	}
	return c, true
}

func (s *Store) Models() []Model {
	if s == nil {
		return []Model{}
	}
	current := s.current.Load()
	fallback := s.prices.Recommendations()
	models := make([]Model, 0, len(current.models))
	add := func(id string) {
		c, _ := current.lookup(id, fallback)
		models = append(models, Model{ID: id, Capabilities: c})
	}
	for _, model := range current.models {
		add(model.ID)
	}
	for _, id := range slices.Sorted(fallback.IDs()) {
		if _, ok := current.index[id]; !ok {
			add(id)
		}
	}
	return models
}

func (s *Store) Start(ctx context.Context) func() {
	if s == nil || s.path == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { s.watch(ctx) })
	return func() { cancel(); workers.Wait() }
}

func (s *Store) watch(ctx context.Context) {
	lastFailure := ""
	for wait(ctx, reloadInterval) {
		changed, err := s.reload()
		if err != nil {
			if err.Error() != lastFailure {
				s.logger.WarnContext(ctx, "reload model capabilities failed", "file", s.path, "error", err)
			}
			lastFailure = err.Error()
			continue
		}
		lastFailure = ""
		if changed {
			s.logger.InfoContext(ctx, "model capabilities reloaded", "file", s.path, "model_count", len(s.current.Load().models))
		}
	}
}

func (s *Store) Reload() (bool, error) {
	if s == nil || s.path == "" {
		return false, nil
	}
	return s.reload()
}

func (s *Store) reload() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := readCatalogFile(s.path)
	if err != nil {
		return false, err
	}
	digest := sha256.Sum256(data)
	if digest == s.digest {
		return false, nil
	}
	models, err := decodeCatalog(data)
	if err != nil {
		return false, err
	}
	s.current.Store(newSnapshot(models))
	s.digest = digest
	return true, nil
}

func readCatalogFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxCatalogFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCatalogFileBytes {
		return nil, errors.New("model capabilities file exceeds 1 MiB")
	}
	return data, nil
}

func newSnapshot(models []Model) *catalogSnapshot {
	index := make(map[string]Capabilities, len(models))
	for _, model := range models {
		index[model.ID] = model.Capabilities
	}
	return &catalogSnapshot{models: models, index: index}
}

func (s *Store) EffortsFor(modelID, backend string) []string {
	return s.Snapshot().EffortsFor(modelID, backend)
}

func (c Capabilities) clone() Capabilities {
	clone := Capabilities{InputModalities: slices.Clone(c.InputModalities), Efforts: cloneEfforts(c.Efforts)}
	if c.ContextWindow != nil {
		clone.ContextWindow = new(*c.ContextWindow)
	}
	if c.MaxOutputTokens != nil {
		clone.MaxOutputTokens = new(*c.MaxOutputTokens)
	}
	return clone
}

func cloneEfforts(efforts *BackendEfforts) *BackendEfforts {
	if efforts == nil {
		return nil
	}
	clone := *efforts
	clone.Messages = slices.Clone(efforts.Messages)
	clone.ChatCompletions = slices.Clone(efforts.ChatCompletions)
	clone.Responses = slices.Clone(efforts.Responses)
	return &clone
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
