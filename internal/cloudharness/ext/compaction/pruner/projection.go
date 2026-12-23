package pruner

import (
	"context"
	"slices"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	ProjectionExtensionName          = "compaction-tool-result-pruner-projection"
	defaultProjectionPriority        = 55
	defaultProjectionPreStepPriority = 6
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
}

type ProjectionEngine struct {
	name            string
	priority        int
	preStepPriority int

	mu       sync.RWMutex
	threadID harness.ThreadID
	targets  map[int]ProjectionTarget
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
	return &ProjectionEngine{
		name:            name,
		priority:        priority,
		preStepPriority: preStepPriority,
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
		e.clearLocked(threadID)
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
		e.clearLocked(threadID)
		return
	}
	e.threadID = threadID
	e.targets = byIndex
}

func (e *ProjectionEngine) Record(threadID harness.ThreadID, targets []ProjectionTarget) {
	if e == nil || threadID == "" || len(targets) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var byIndex map[int]ProjectionTarget
	if e.threadID == threadID && len(e.targets) > 0 {
		byIndex = make(map[int]ProjectionTarget, len(e.targets)+len(targets))
		for k, v := range e.targets {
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
	e.threadID = threadID
	e.targets = byIndex
}

func (e *ProjectionEngine) Reset(threadID harness.ThreadID) {
	if e == nil || threadID == "" {
		return
	}
	e.mu.Lock()
	e.clearLocked(threadID)
	e.mu.Unlock()
}

func (e *ProjectionEngine) Project(threadID harness.ThreadID, history []harness.Message) []harness.Message {
	if e == nil || threadID == "" || len(history) == 0 {
		return history
	}
	e.mu.RLock()
	if e.threadID != threadID || len(e.targets) == 0 {
		e.mu.RUnlock()
		return history
	}
	var projected []harness.Message
	for idx, target := range e.targets {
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

func (e *ProjectionEngine) clearLocked(threadID harness.ThreadID) {
	if e.threadID != threadID {
		return
	}
	e.threadID = ""
	e.targets = nil
}
