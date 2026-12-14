package pruner

import (
	"container/list"
	"context"
	"slices"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	ProjectionExtensionName          = "compaction-tool-result-pruner-projection"
	defaultProjectionPriority        = 55
	defaultProjectionPreStepPriority = 6
	defaultMaxProjectionThreads      = 4096
)

type ProjectionTarget struct {
	MessageIndex int
	CallID       harness.ToolCallID
	HeadChars    int
	TailChars    int
}

type ProjectionOptions struct {
	Name            string
	Priority        int
	PreStepPriority int
	MaxThreads      int
}

type projectionThreadEntry struct {
	threadID harness.ThreadID
	targets  map[int]ProjectionTarget
}

type ProjectionEngine struct {
	name            string
	priority        int
	preStepPriority int
	maxThreads      int

	mu      sync.RWMutex
	entries map[harness.ThreadID]*list.Element
	order   *list.List
}

func NewProjectionEngine(opts ProjectionOptions) *ProjectionEngine {
	name := opts.Name
	if name == "" {
		name = ProjectionExtensionName
	}
	priority := opts.Priority
	if priority == 0 {
		priority = defaultProjectionPriority
	}
	preStepPriority := opts.PreStepPriority
	if preStepPriority == 0 {
		preStepPriority = defaultProjectionPreStepPriority
	}
	maxThreads := opts.MaxThreads
	if maxThreads <= 0 {
		maxThreads = defaultMaxProjectionThreads
	}
	return &ProjectionEngine{
		name:            name,
		priority:        priority,
		preStepPriority: preStepPriority,
		maxThreads:      maxThreads,
		entries:         make(map[harness.ThreadID]*list.Element),
		order:           list.New(),
	}
}

func (e *ProjectionEngine) Name() string {
	return e.name
}

func (e *ProjectionEngine) Register(b *harness.ExtensionBuilder) error {
	b.UseHistoryProjector(e.name, e.priority, e.projectHistory)
	b.UsePreStep(e.name, e.preStepPriority, e.preStepMiddleware)
	return nil
}

func (e *ProjectionEngine) ReplaceRecorded(threadID harness.ThreadID, targets []ProjectionTarget) {
	if e == nil || threadID == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(targets) == 0 {
		e.deleteLocked(threadID)
		return
	}
	byIndex := make(map[int]ProjectionTarget, len(targets))
	for _, target := range targets {
		if target.MessageIndex < 0 || target.HeadChars < 0 || target.TailChars < 0 {
			continue
		}
		if _, exists := byIndex[target.MessageIndex]; !exists {
			byIndex[target.MessageIndex] = target
		}
	}
	if len(byIndex) == 0 {
		e.deleteLocked(threadID)
		return
	}
	e.putLocked(threadID, byIndex)
}

func (e *ProjectionEngine) Record(threadID harness.ThreadID, targets []ProjectionTarget) {
	if e == nil || threadID == "" || len(targets) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var byIndex map[int]ProjectionTarget
	if elem, ok := e.entries[threadID]; ok {
		existing := elem.Value.(*projectionThreadEntry).targets
		byIndex = make(map[int]ProjectionTarget, len(existing)+len(targets))
		for k, v := range existing {
			byIndex[k] = v
		}
	} else {
		byIndex = make(map[int]ProjectionTarget, len(targets))
	}
	for _, target := range targets {
		if target.MessageIndex < 0 || target.HeadChars < 0 || target.TailChars < 0 {
			continue
		}
		if _, exists := byIndex[target.MessageIndex]; !exists {
			byIndex[target.MessageIndex] = target
		}
	}
	if len(byIndex) == 0 {
		return
	}
	e.putLocked(threadID, byIndex)
}

func (e *ProjectionEngine) Reset(threadID harness.ThreadID) {
	if e == nil || threadID == "" {
		return
	}
	e.mu.Lock()
	e.deleteLocked(threadID)
	e.mu.Unlock()
}

func (e *ProjectionEngine) Project(threadID harness.ThreadID, history []harness.Message) []harness.Message {
	if e == nil || threadID == "" || len(history) == 0 {
		return history
	}
	e.mu.RLock()
	elem, ok := e.entries[threadID]
	if !ok {
		e.mu.RUnlock()
		return history
	}
	targets := elem.Value.(*projectionThreadEntry).targets
	if len(targets) == 0 {
		e.mu.RUnlock()
		return history
	}
	var projected []harness.Message
	for idx, target := range targets {
		if idx < 0 || idx >= len(history) {
			continue
		}
		toolRes, isTool := history[idx].(harness.ToolResult)
		if !isTool {
			continue
		}
		if target.CallID != "" && toolRes.CallID != target.CallID {
			continue
		}
		updated, changed := PruneToolResultWithBudget(toolRes, target.HeadChars, target.TailChars)
		if !changed {
			continue
		}
		if projected == nil {
			projected = slices.Clone(history)
		}
		projected[idx] = updated
	}
	e.mu.RUnlock()
	if projected == nil {
		return history
	}
	return projected
}

func (e *ProjectionEngine) projectHistory(_ context.Context, input harness.HistoryProjectionInput, history []harness.Message) ([]harness.Message, error) {
	return e.Project(input.ThreadID, history), nil
}

func (e *ProjectionEngine) preStepMiddleware(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	req.History = e.Project(req.ThreadID, req.History)
	return next(ctx, req)
}

func (e *ProjectionEngine) putLocked(threadID harness.ThreadID, targets map[int]ProjectionTarget) {
	if elem, ok := e.entries[threadID]; ok {
		elem.Value.(*projectionThreadEntry).targets = targets
		e.order.MoveToFront(elem)
		return
	}
	elem := e.order.PushFront(&projectionThreadEntry{
		threadID: threadID,
		targets:  targets,
	})
	e.entries[threadID] = elem
	for e.order.Len() > e.maxThreads {
		back := e.order.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*projectionThreadEntry)
		delete(e.entries, entry.threadID)
		e.order.Remove(back)
	}
}

func (e *ProjectionEngine) deleteLocked(threadID harness.ThreadID) {
	if elem, ok := e.entries[threadID]; ok {
		delete(e.entries, threadID)
		e.order.Remove(elem)
	}
}
