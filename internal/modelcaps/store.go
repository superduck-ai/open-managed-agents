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
)

const (
	maxCatalogFileBytes = 1 << 20
	reloadInterval      = 10 * time.Second
)

type snapshot struct {
	models []Model
	index  map[string]Capabilities
}

type Store struct {
	path    string
	logger  *slog.Logger
	current atomic.Pointer[snapshot]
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

func (s *Store) Lookup(modelID string) (Capabilities, bool) {
	if s == nil {
		return Capabilities{}, false
	}
	capabilities, ok := s.current.Load().index[modelID]
	if !ok {
		return Capabilities{}, false
	}
	return capabilities.clone(), true
}

func (s *Store) Models() []Model {
	if s == nil {
		return []Model{}
	}
	current := s.current.Load().models
	models := make([]Model, len(current))
	for index, model := range current {
		models[index] = Model{ID: model.ID, Capabilities: model.Capabilities.clone()}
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

func newSnapshot(models []Model) *snapshot {
	index := make(map[string]Capabilities, len(models))
	for _, model := range models {
		index[model.ID] = model.Capabilities
	}
	return &snapshot{models: models, index: index}
}

func (s *Store) SupportsEffort(modelID, backend, level string) bool {
	capabilities, ok := s.Lookup(modelID)
	return ok && slices.Contains(capabilities.EffortsFor(backend), level)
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
