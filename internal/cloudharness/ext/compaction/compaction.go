package compaction

import (
	"context"
	"slices"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const AutoCompactionExtensionName = "auto-compaction"

type CompactionTrigger string

const (
	TriggerPressure        CompactionTrigger = "pressure"
	TriggerContextOverflow CompactionTrigger = "context-overflow"
)

type TokenMeter interface {
	MeasureHistory(prompt harness.AssembledPrompt, history []harness.Message) HistoryMeasurement
	EstimateMessage(msg harness.Message) int64
}

type MeasureInput struct {
	ThreadID        harness.ThreadID
	Provider        string
	Model           string
	APIBackend      string
	Effort          string
	MaxOutputTokens int64
	Tools           []harness.ToolSchema
	Prompt          harness.AssembledPrompt
	History         []harness.Message
}

type ContextualTokenMeter interface {
	TokenMeter
	MeasureRequest(ctx context.Context, input MeasureInput) (HistoryMeasurement, error)
}

type ResettableTokenMeter interface {
	TokenMeter
	ResetThread(threadID harness.ThreadID)
}

type HistoryMeasurement struct {
	TotalTokens            int64
	MessageTokens          []int64
	MessageHeuristicTokens []int64
}

type DefaultTokenMeter struct{}

func (DefaultTokenMeter) MeasureHistory(prompt harness.AssembledPrompt, history []harness.Message) HistoryMeasurement {
	msgTokens := make([]int64, len(history))
	total := harness.EstimatePromptTokens(prompt.System, nil, prompt.RuntimeReminder)
	for i, msg := range history {
		tokens := harness.EstimateMessageTokens(msg)
		msgTokens[i] = tokens
		total += tokens
	}
	return HistoryMeasurement{
		TotalTokens:   total,
		MessageTokens: msgTokens,
	}
}

func (DefaultTokenMeter) EstimateMessage(msg harness.Message) int64 {
	return harness.EstimateMessageTokens(msg)
}

type PrunedToolResult struct {
	Index          int
	CallID         harness.ToolCallID
	CharsBefore    int
	CharsAfter     int
	ShadowedTokens int64
}

type PruneResult struct {
	Pruned       []PrunedToolResult
	CharsRemoved int
}

type HistoryPruner interface {
	PruneHistory(history []harness.Message) ([]harness.Message, PruneResult)
}

type SummaryErrorRecoverer func(ctx context.Context, threadID harness.ThreadID, history []harness.Message, start, end int, err error) ([]harness.Message, bool)

type CompactionResult struct {
	RawOutput       []harness.AssistantBlock
	CompactionID    string
	SourceCommandID string
	Start           int
	End             int
	ShadowedCount   int
	ShadowedTokens  int64
	Summary         string
	Provider        string
	Model           string
	MaxTokens       int
	Usage           *harness.Usage
	History         []harness.Message
}

func CloneHistory(history []harness.Message) []harness.Message {
	if history == nil {
		return nil
	}
	return slices.Clone(history)
}

type autoCompactionExtension struct {
	priority int
}

func NewAutoCompactionExtension() harness.Extension {
	return autoCompactionExtension{priority: 100}
}

func (autoCompactionExtension) Name() string {
	return AutoCompactionExtensionName
}

func (e autoCompactionExtension) Register(b *harness.ExtensionBuilder) error {
	b.UsePostModel(AutoCompactionExtensionName, e.priority, func(ctx context.Context, req harness.PostModelRequest, next harness.PostModelNext) (harness.PostModelDecision, error) {
		decision, err := next(ctx, req)
		if err != nil {
			return decision, err
		}
		if decision.RequestCompaction {
			return decision, nil
		}
		usedTokens := harness.StepContextTokens(req.Usage, req.EstimatedInput, req.EstimatedOutput)
		if harness.ShouldAutoCompact(req.ContextWindow, usedTokens) {
			decision.RequestCompaction = true
			decision.PreCompactionTokens = usedTokens
		}
		return decision, nil
	})
	return nil
}
