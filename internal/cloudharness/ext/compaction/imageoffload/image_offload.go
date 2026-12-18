package imageoffload

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

const (
	ExtensionName              = "compaction-image-offload"
	RequiredCode               = "IMAGE_OFFLOAD_REQUIRED"
	DefaultPlaceholder         = "[Earlier image omitted to preserve context budget]"
	DefaultTextOnlyPlaceholder = "[Image omitted: this model does not accept image inputs]"
	DefaultMaxThreads          = 4096
	defaultPriority            = 100
)

type RequestBudget struct {
	MaxImages    int
	MaxBytes     int64
	CountQuantum int
	ByteQuantum  int64
}

func RequiredOffloadCount(lengths []int64, budget RequestBudget) int {
	var total int64
	for _, size := range lengths {
		total += size
	}
	excessCount := 0
	if budget.MaxImages > 0 && len(lengths) > budget.MaxImages {
		excessCount = len(lengths) - budget.MaxImages
	}
	var excessBytes int64
	if budget.MaxBytes > 0 && total > budget.MaxBytes {
		excessBytes = total - budget.MaxBytes
	}
	if excessCount == 0 && excessBytes == 0 {
		return 0
	}
	countQuantum := max(1, budget.CountQuantum)
	byteQuantum := max(int64(1), budget.ByteQuantum)
	removeCount := 0
	if excessCount > 0 {
		removeCount = ((excessCount + countQuantum - 1) / countQuantum) * countQuantum
	}
	var removeBytes int64
	if excessBytes > 0 {
		removeBytes = ((excessBytes + byteQuantum - 1) / byteQuantum) * byteQuantum
	}
	count := 0
	var removedBytes int64
	for _, imageBytes := range lengths {
		byteTargetMet := removeBytes == 0 ||
			(byteQuantum == 1 && removedBytes >= removeBytes) ||
			(byteQuantum > 1 && removedBytes > removeBytes)
		if count >= removeCount && byteTargetMet {
			break
		}
		removedBytes += imageBytes
		count++
	}
	return count
}

var ErrInvalidSelection = errors.New("image/offload")

type RequiredError struct {
	Message       string
	OffloadImages int
}

func (e *RequiredError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return "request images exceed the route budget"
}

func (e *RequiredError) ErrorCode() string {
	return RequiredCode
}

type Target struct {
	MessageIndex int
	ImageIndexes []int
}

type Decision struct {
	Targets []Target
}

func OffloadMessageImages(msg harness.Message, indexes []int) (harness.Message, error) {
	if err := validateImageIndexes(indexes); err != nil {
		return nil, err
	}
	switch value := msg.(type) {
	case harness.UserMessage:
		return offloadUserMessageImages(value, indexes)
	case harness.ToolResult:
		return offloadToolResultImages(value, indexes)
	default:
		return nil, fmt.Errorf("%w: target must be user message or tool result", ErrInvalidSelection)
	}
}

func offloadUserMessageImages(msg harness.UserMessage, indexes []int) (harness.UserMessage, error) {
	blocks := slices.Clone(msg.Blocks)
	imageIndex := 0
	selected := 0
	for i, block := range blocks {
		if block.Type != "image" {
			continue
		}
		if selected < len(indexes) && imageIndex == indexes[selected] {
			if block.Offloaded {
				return harness.UserMessage{}, fmt.Errorf("%w: image index %d is already offloaded", ErrInvalidSelection, imageIndex)
			}
			block.Offloaded = true
			blocks[i] = block
			selected++
		}
		imageIndex++
	}
	if selected != len(indexes) {
		return harness.UserMessage{}, fmt.Errorf("%w: image index %d does not exist", ErrInvalidSelection, indexes[selected])
	}
	updated := msg
	updated.Blocks = blocks
	return updated, nil
}

func offloadToolResultImages(msg harness.ToolResult, indexes []int) (harness.ToolResult, error) {
	media := slices.Clone(msg.Media)
	selected := 0
	for imageIndex, item := range media {
		if selected < len(indexes) && imageIndex == indexes[selected] {
			if item.Offloaded {
				return harness.ToolResult{}, fmt.Errorf("%w: image index %d is already offloaded", ErrInvalidSelection, imageIndex)
			}
			item.Offloaded = true
			media[imageIndex] = item
			selected++
		}
	}
	if selected != len(indexes) {
		return harness.ToolResult{}, fmt.Errorf("%w: image index %d does not exist", ErrInvalidSelection, indexes[selected])
	}
	updated := msg
	updated.Media = media
	return updated, nil
}

func validateImageIndexes(indexes []int) error {
	if len(indexes) == 0 {
		return fmt.Errorf("%w: each target must contain nonempty imageIndexes", ErrInvalidSelection)
	}
	previous := -1
	for _, idx := range indexes {
		if idx < 0 || idx <= previous {
			return fmt.Errorf("%w: imageIndexes must be strictly increasing non-negative integers", ErrInvalidSelection)
		}
		previous = idx
	}
	return nil
}

func ApplyTargets(history []harness.Message, targets []Target) ([]harness.Message, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: data must contain a nonempty targets array", ErrInvalidSelection)
	}
	seen := make(map[int]struct{}, len(targets))
	projected := compaction.CloneHistory(history)
	for _, target := range targets {
		if target.MessageIndex < 0 {
			return nil, fmt.Errorf("%w: target message index %d must be non-negative", ErrInvalidSelection, target.MessageIndex)
		}
		if _, dup := seen[target.MessageIndex]; dup {
			return nil, fmt.Errorf("%w: duplicate target message index %d", ErrInvalidSelection, target.MessageIndex)
		}
		seen[target.MessageIndex] = struct{}{}
		if target.MessageIndex >= len(history) {
			return nil, fmt.Errorf("%w: target message index %d is not a current history node", ErrInvalidSelection, target.MessageIndex)
		}
		updated, err := OffloadMessageImages(projected[target.MessageIndex], target.ImageIndexes)
		if err != nil {
			return nil, err
		}
		projected[target.MessageIndex] = updated
	}
	return projected, nil
}

func SelectOldestTargets(history []harness.Message, count int, scopeIndices []int) []Target {
	if count <= 0 || len(history) == 0 {
		return nil
	}
	var allowed map[int]struct{}
	if scopeIndices != nil {
		allowed = make(map[int]struct{}, len(scopeIndices))
		for _, idx := range scopeIndices {
			allowed[idx] = struct{}{}
		}
	}
	var targets []Target
	remaining := count
	for msgIdx, msg := range history {
		if remaining <= 0 {
			break
		}
		if allowed != nil {
			if _, ok := allowed[msgIdx]; !ok {
				continue
			}
		}
		indexes := collectRetainedImageIndexes(msg, remaining)
		if len(indexes) == 0 {
			continue
		}
		targets = append(targets, Target{
			MessageIndex: msgIdx,
			ImageIndexes: indexes,
		})
		remaining -= len(indexes)
	}
	return targets
}

func collectRetainedImageIndexes(msg harness.Message, limit int) []int {
	if limit <= 0 {
		return nil
	}
	var indexes []int
	switch value := msg.(type) {
	case harness.UserMessage:
		imageIdx := 0
		for _, block := range value.Blocks {
			if block.Type != "image" {
				continue
			}
			if !block.Offloaded {
				indexes = append(indexes, imageIdx)
				if len(indexes) == limit {
					return indexes
				}
			}
			imageIdx++
		}
	case harness.ToolResult:
		for imageIdx, item := range value.Media {
			if !item.Offloaded {
				indexes = append(indexes, imageIdx)
				if len(indexes) == limit {
					return indexes
				}
			}
		}
	}
	return indexes
}

func ProjectOffloaded(history []harness.Message, placeholder string) []harness.Message {
	if placeholder == "" {
		placeholder = DefaultPlaceholder
	}
	return projectImages(history, placeholder, false)
}

func ProjectTextOnlyImages(history []harness.Message, placeholder string) []harness.Message {
	if placeholder == "" {
		placeholder = DefaultTextOnlyPlaceholder
	}
	return projectImages(history, placeholder, true)
}

func projectImages(history []harness.Message, placeholder string, includeRetained bool) []harness.Message {
	if len(history) == 0 {
		return compaction.CloneHistory(history)
	}
	projected := compaction.CloneHistory(history)
	for i, msg := range projected {
		switch value := msg.(type) {
		case harness.UserMessage:
			if len(value.Blocks) == 0 {
				continue
			}
			changed := false
			blocks := slices.Clone(value.Blocks)
			for j, block := range blocks {
				if block.Type == "image" && (block.Offloaded || includeRetained) {
					blocks[j] = harness.UserContentBlock{Type: "text", Text: placeholder}
					changed = true
				}
			}
			if changed {
				value.Blocks = blocks
				projected[i] = value
			}
		case harness.ToolResult:
			if len(value.Media) == 0 {
				continue
			}
			kept := make([]harness.ToolMedia, 0, len(value.Media))
			dropped := 0
			for _, item := range value.Media {
				if item.Offloaded || includeRetained {
					dropped++
					continue
				}
				kept = append(kept, item)
			}
			if dropped > 0 {
				value.Media = kept
				for range dropped {
					if value.Text == "" {
						value.Text = placeholder
					} else {
						value.Text += "\n" + placeholder
					}
				}
				projected[i] = value
			}
		}
	}
	return projected
}

type EngineOptions struct {
	Name            string
	Priority        int
	PreStepPriority int
	MaxThreads      int
	ExtractCount    func(err error, errorType string) (int, bool)
	OnDecision      func(ctx context.Context, threadID harness.ThreadID, decision Decision)
	ProjectToText   bool
	OffloadedText   string
}

type decisionThreadEntry struct {
	threadID  harness.ThreadID
	decisions []Decision
}

type Engine struct {
	name            string
	priority        int
	preStepPriority int
	maxThreads      int
	extractCount    func(err error, errorType string) (int, bool)
	onDecision      func(ctx context.Context, threadID harness.ThreadID, decision Decision)
	projectToText   bool
	offloadedText   string

	mu      sync.Mutex
	entries map[harness.ThreadID]*list.Element
	order   *list.List
}

func NewEngine(opts EngineOptions) *Engine {
	name := opts.Name
	if name == "" {
		name = ExtensionName
	}
	priority := opts.Priority
	if priority == 0 {
		priority = defaultPriority
	}
	maxThreads := opts.MaxThreads
	if maxThreads <= 0 {
		maxThreads = DefaultMaxThreads
	}
	extract := opts.ExtractCount
	if extract == nil {
		extract = defaultExtractCount
	}
	return &Engine{
		name:            name,
		priority:        priority,
		preStepPriority: opts.PreStepPriority,
		maxThreads:      maxThreads,
		extractCount:    extract,
		onDecision:      opts.OnDecision,
		projectToText:   opts.ProjectToText,
		offloadedText:   opts.OffloadedText,
		entries:         make(map[harness.ThreadID]*list.Element),
		order:           list.New(),
	}
}

func defaultExtractCount(err error, _ string) (int, bool) {
	var offloadErr *RequiredError
	if errors.As(err, &offloadErr) && offloadErr.OffloadImages > 0 {
		return offloadErr.OffloadImages, true
	}
	return 0, false
}

func (e *Engine) Name() string {
	return e.name
}

func (e *Engine) Register(b *harness.ExtensionBuilder) error {
	if e.preStepPriority > 0 {
		b.UsePreStep(e.name, e.preStepPriority, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
			req.History = e.ApplyRecorded(req.ThreadID, req.History)
			return next(ctx, req)
		})
	}
	b.UseHistoryProjector(e.name, e.priority, func(_ context.Context, input harness.HistoryProjectionInput, history []harness.Message) ([]harness.Message, error) {
		projected := e.ApplyRecorded(input.ThreadID, history)
		if e.projectToText {
			projected = ProjectOffloaded(projected, e.offloadedText)
		}
		return projected, nil
	})
	b.UseModelError(e.name, e.priority, func(ctx context.Context, req harness.ModelErrorRequest, next harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
		if ctx.Err() != nil {
			return next(ctx, req)
		}
		count, ok := e.extractCount(req.Error, req.ErrorType)
		if !ok || count <= 0 {
			return next(ctx, req)
		}
		nextHistory, recorded := e.offload(ctx, req.ThreadID, req.History, count, nil)
		if !recorded {
			return next(ctx, req)
		}
		if ctx.Err() != nil {
			return harness.ModelErrorDecision{
				Action:  harness.ModelErrorPropagate,
				History: nextHistory,
				Prompt:  req.Prompt,
				Err:     ctx.Err(),
			}, nil
		}
		if e.projectToText {
			nextHistory = ProjectOffloaded(nextHistory, e.offloadedText)
		}
		return harness.ModelErrorDecision{
			Action:  harness.ModelErrorRetry,
			History: nextHistory,
			Prompt:  req.Prompt,
		}, nil
	})
	return nil
}

func (e *Engine) RecoverSummaryError(
	ctx context.Context,
	threadID harness.ThreadID,
	history []harness.Message,
	spanStart, spanEnd int,
	err error,
) ([]harness.Message, bool) {
	if ctx.Err() != nil {
		return history, false
	}
	count, ok := e.extractCount(err, "")
	if !ok || count <= 0 {
		return history, false
	}
	if spanStart < 0 || spanEnd >= len(history) || spanStart > spanEnd {
		return history, false
	}
	scope := make([]int, 0, spanEnd-spanStart+1)
	for i := spanStart; i <= spanEnd; i++ {
		scope = append(scope, i)
	}
	return e.offload(ctx, threadID, history, count, scope)
}

func (e *Engine) offload(
	ctx context.Context,
	threadID harness.ThreadID,
	history []harness.Message,
	count int,
	scope []int,
) ([]harness.Message, bool) {
	targets := SelectOldestTargets(history, count, scope)
	if len(targets) == 0 {
		return history, false
	}
	nextHistory, err := ApplyTargets(history, targets)
	if err != nil {
		return history, false
	}
	decision := Decision{Targets: cloneTargets(targets)}
	e.mu.Lock()
	var next []Decision
	if elem, ok := e.entries[threadID]; ok {
		existing := elem.Value.(*decisionThreadEntry).decisions
		next = make([]Decision, len(existing)+1)
		copy(next, existing)
		next[len(existing)] = decision
	} else {
		next = []Decision{decision}
	}
	e.putDecisionsLocked(threadID, next)
	e.mu.Unlock()
	if e.onDecision != nil {
		e.onDecision(ctx, threadID, Decision{Targets: cloneTargets(targets)})
	}
	return nextHistory, true
}

func (e *Engine) ApplyRecorded(threadID harness.ThreadID, history []harness.Message) []harness.Message {
	e.mu.Lock()
	var recorded []Decision
	if elem, ok := e.entries[threadID]; ok {
		e.order.MoveToFront(elem)
		recorded = slices.Clone(elem.Value.(*decisionThreadEntry).decisions)
	}
	e.mu.Unlock()
	if len(recorded) == 0 {
		return compaction.CloneHistory(history)
	}
	current := compaction.CloneHistory(history)
	for _, decision := range recorded {
		for _, target := range decision.Targets {
			if target.MessageIndex < 0 || target.MessageIndex >= len(current) {
				continue
			}
			updated, err := applyUnmarkedImageIndexes(current[target.MessageIndex], target.ImageIndexes)
			if err == nil {
				current[target.MessageIndex] = updated
			}
		}
	}
	return current
}

func applyUnmarkedImageIndexes(msg harness.Message, indexes []int) (harness.Message, error) {
	filtered := make([]int, 0, len(indexes))
	switch value := msg.(type) {
	case harness.UserMessage:
		imageIdx := 0
		idxPos := 0
		for _, block := range value.Blocks {
			if block.Type != "image" {
				continue
			}
			if idxPos < len(indexes) && imageIdx == indexes[idxPos] {
				if !block.Offloaded {
					filtered = append(filtered, imageIdx)
				}
				idxPos++
			}
			imageIdx++
		}
	case harness.ToolResult:
		for _, idx := range indexes {
			if idx >= 0 && idx < len(value.Media) && !value.Media[idx].Offloaded {
				filtered = append(filtered, idx)
			}
		}
	default:
		return msg, nil
	}
	if len(filtered) == 0 {
		return msg, nil
	}
	return OffloadMessageImages(msg, filtered)
}

func (e *Engine) Decisions(threadID harness.ThreadID) []Decision {
	e.mu.Lock()
	defer e.mu.Unlock()
	elem, ok := e.entries[threadID]
	if !ok {
		return nil
	}
	src := elem.Value.(*decisionThreadEntry).decisions
	if len(src) == 0 {
		return nil
	}
	out := make([]Decision, len(src))
	for i, d := range src {
		out[i] = Decision{Targets: cloneTargets(d.Targets)}
	}
	return out
}

func (e *Engine) ReplaceRecorded(threadID harness.ThreadID, decisions []Decision) {
	e.mu.Lock()
	if len(decisions) == 0 {
		e.deleteDecisionsLocked(threadID)
	} else {
		copied := make([]Decision, len(decisions))
		for i, decision := range decisions {
			copied[i] = Decision{Targets: cloneTargets(decision.Targets)}
		}
		e.putDecisionsLocked(threadID, copied)
	}
	e.mu.Unlock()
}

func (e *Engine) Reset(threadID harness.ThreadID) {
	e.mu.Lock()
	e.deleteDecisionsLocked(threadID)
	e.mu.Unlock()
}

func (e *Engine) putDecisionsLocked(threadID harness.ThreadID, decisions []Decision) {
	if elem, ok := e.entries[threadID]; ok {
		elem.Value.(*decisionThreadEntry).decisions = decisions
		e.order.MoveToFront(elem)
		return
	}
	elem := e.order.PushFront(&decisionThreadEntry{
		threadID:  threadID,
		decisions: decisions,
	})
	e.entries[threadID] = elem
	for e.order.Len() > e.maxThreads {
		victim := e.order.Back()
		if victim == nil {
			break
		}
		e.deleteDecisionsLocked(victim.Value.(*decisionThreadEntry).threadID)
	}
}

func (e *Engine) deleteDecisionsLocked(threadID harness.ThreadID) {
	if elem, ok := e.entries[threadID]; ok {
		delete(e.entries, threadID)
		e.order.Remove(elem)
	}
}

func cloneTargets(targets []Target) []Target {
	out := make([]Target, len(targets))
	for i, target := range targets {
		out[i] = Target{
			MessageIndex: target.MessageIndex,
			ImageIndexes: slices.Clone(target.ImageIndexes),
		}
	}
	return out
}

type recentLimitExtension struct {
	name            string
	priority        int
	maxRecentImages int
	placeholder     string
}

func NewRecentLimitExtension(name string, priority int, maxRecentImages int, placeholder string) harness.Extension {
	return recentLimitExtension{
		name:            name,
		priority:        priority,
		maxRecentImages: maxRecentImages,
		placeholder:     placeholder,
	}
}

func (e recentLimitExtension) Name() string {
	return e.name
}

func (e recentLimitExtension) Register(b *harness.ExtensionBuilder) error {
	if e.maxRecentImages < 0 {
		return fmt.Errorf("%w: image offload %q max recent images must be non-negative", harness.ErrInvalidExtension, e.name)
	}
	placeholder := e.placeholder
	if placeholder == "" {
		placeholder = DefaultPlaceholder
	}
	b.UseHistoryProjector(e.name, e.priority, func(_ context.Context, _ harness.HistoryProjectionInput, history []harness.Message) ([]harness.Message, error) {
		return offloadOlderImages(history, e.maxRecentImages, placeholder), nil
	})
	return nil
}

func offloadOlderImages(history []harness.Message, keepRecent int, placeholder string) []harness.Message {
	totalImages := countRetainedImages(history)
	if totalImages <= keepRecent {
		return history
	}
	targets := SelectOldestTargets(history, totalImages-keepRecent, nil)
	if len(targets) == 0 {
		return history
	}
	marked, err := ApplyTargets(history, targets)
	if err != nil {
		return history
	}
	return ProjectOffloaded(marked, placeholder)
}

func countRetainedImages(history []harness.Message) int {
	count := 0
	for _, msg := range history {
		switch value := msg.(type) {
		case harness.UserMessage:
			for _, block := range value.Blocks {
				if block.Type == "image" && !block.Offloaded {
					count++
				}
			}
		case harness.ToolResult:
			for _, item := range value.Media {
				if !item.Offloaded {
					count++
				}
			}
		}
	}
	return count
}
