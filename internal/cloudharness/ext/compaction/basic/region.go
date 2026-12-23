package basic

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

var ErrInvalidRegion = errors.New("compactRegion")

type CompactableRange struct {
	Start int
	End   int
}

func SelectCompactableRange(history []harness.Message, measurement compaction.HistoryMeasurement, retainTokens int64) (*CompactableRange, error) {
	if len(history) == 0 {
		return nil, nil
	}
	if len(measurement.MessageTokens) != len(history) {
		return nil, fmt.Errorf("%w: token-meter surface does not match history length (%d != %d)", ErrInvalidRegion, len(measurement.MessageTokens), len(history))
	}
	cuts, err := compaction.ToolPairingCuts(history)
	if err != nil {
		return nil, err
	}
	var accumulated int64
	keepFromIdx := len(history)
	retainedRealMessage := false
	for idx := len(history) - 1; idx >= 0; idx-- {
		accumulated += measurement.MessageTokens[idx]
		keepFromIdx = idx
		if !isTrailingInjectedReminder(history[idx]) {
			retainedRealMessage = true
		}
		if accumulated >= retainTokens && retainedRealMessage {
			break
		}
	}
	if keepFromIdx <= 0 {
		return nil, nil
	}
	for keepFromIdx > 0 && !cuts[keepFromIdx] {
		keepFromIdx--
	}
	if keepFromIdx <= 0 {
		return nil, nil
	}
	return &CompactableRange{Start: 0, End: keepFromIdx - 1}, nil
}

func isTrailingInjectedReminder(msg harness.Message) bool {
	user, ok := msg.(harness.UserMessage)
	if !ok || user.Source == nil {
		return false
	}
	switch user.Source.Kind {
	case harness.MessageSourceTimeContext, harness.MessageSourceRuntimeContext, harness.MessageSourceSkillCatalog, harness.MessageSourceMCPInstructions:
		return true
	default:
		return false
	}
}

func ValidateRegion(history []harness.Message, start, end int) error {
	if len(history) == 0 {
		return fmt.Errorf("%w: history is empty", ErrInvalidRegion)
	}
	if start < 0 || start >= len(history) {
		return fmt.Errorf("%w: start index %d not found in surface", ErrInvalidRegion, start)
	}
	if end < 0 || end >= len(history) {
		return fmt.Errorf("%w: end index %d not found in surface", ErrInvalidRegion, end)
	}
	if start > end {
		return fmt.Errorf("%w: start index %d is after end index %d", ErrInvalidRegion, start, end)
	}
	cuts, err := compaction.ToolPairingCuts(history)
	if err != nil {
		return err
	}
	if !cuts[start] {
		return fmt.Errorf("%w: start index %d is not a balanced boundary", ErrInvalidRegion, start)
	}
	if !cuts[end+1] {
		return fmt.Errorf("%w: end index %d is not a balanced boundary", ErrInvalidRegion, end)
	}
	return nil
}

type regionCompactParams struct {
	threadID                 harness.ThreadID
	target                   ModelTarget
	apiBackend               string
	effort                   string
	reservedCompletionTokens int
	tools                    []harness.ToolSchema
	prompt                   harness.AssembledPrompt
	history                  []harness.Message
	start                    int
	end                      int
	summaryTarget            ModelTarget
	maxTokens                int
	sourceCommandID          string
	meter                    compaction.TokenMeter
	summarizer               Summarizer
	recover                  compaction.SummaryErrorRecoverer
}

func compactHistoryRegion(ctx context.Context, params regionCompactParams) (*compaction.CompactionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateRegion(params.history, params.start, params.end); err != nil {
		return nil, err
	}
	if params.summarizer == nil {
		return nil, ErrNoSummaryModel
	}
	meter := params.meter
	if meter == nil {
		meter = compaction.DefaultTokenMeter{}
	}
	currentHistory := compaction.CloneHistory(params.history)
	var summaryRes SummaryResult
	var shadowedRoutedTokens int64
	var shadowedHeuristicTokens int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		measurement, measureErr := measureRegionHistory(ctx, meter, params, currentHistory)
		if measureErr != nil {
			return nil, measureErr
		}
		if len(measurement.MessageTokens) != len(currentHistory) {
			return nil, fmt.Errorf("%w: token-meter surface does not match history length", ErrInvalidRegion)
		}
		useHeuristic := len(measurement.MessageHeuristicTokens) == len(currentHistory)
		shadowedRoutedTokens = 0
		shadowedHeuristicTokens = 0
		for i := params.start; i <= params.end; i++ {
			shadowedRoutedTokens += measurement.MessageTokens[i]
			if useHeuristic {
				shadowedHeuristicTokens += measurement.MessageHeuristicTokens[i]
			}
		}
		if !useHeuristic {
			shadowedHeuristicTokens = shadowedRoutedTokens
		}
		input := SummarizationInput{
			ThreadID:     params.threadID,
			SystemPrompt: params.prompt.System,
			Messages:     compaction.CloneHistory(currentHistory[params.start : params.end+1]),
			Provider:     params.summaryTarget.Provider,
			Model:        params.summaryTarget.Model,
			MaxTokens:    params.maxTokens,
		}
		res, err := params.summarizer.Summarize(ctx, input)
		if err == nil {
			summaryRes = res
			break
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if params.recover == nil {
			return nil, err
		}
		updatedHistory, recovered := params.recover(ctx, params.threadID, currentHistory, params.start, params.end, err)
		if !recovered {
			return nil, err
		}
		currentHistory = updatedHistory
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateSummaryText(summaryRes.Summary); err != nil {
		return nil, err
	}
	compactionID := newCompactionID()
	checkpoint := compaction.CheckpointMessage(summaryRes.Summary, compactionID, params.sourceCommandID)
	framedTokens := meter.EstimateMessage(checkpoint)
	if framedTokens >= shadowedRoutedTokens {
		return nil, fmt.Errorf("%w (%d estimated framed tokens >= %d)", ErrSummaryNotSmaller, framedTokens, shadowedRoutedTokens)
	}
	replaced := make([]harness.Message, 0, len(currentHistory)-(params.end-params.start))
	replaced = append(replaced, currentHistory[:params.start]...)
	replaced = append(replaced, checkpoint)
	replaced = append(replaced, currentHistory[params.end+1:]...)
	provider := summaryRes.Provider
	if provider == "" {
		provider = params.summaryTarget.Provider
	}
	model := summaryRes.Model
	if model == "" {
		model = params.summaryTarget.Model
	}
	maxTokens := summaryRes.MaxTokens
	if maxTokens == 0 {
		maxTokens = params.maxTokens
	}
	return &compaction.CompactionResult{
		CompactionID:    compactionID,
		SourceCommandID: params.sourceCommandID,
		Start:           params.start,
		End:             params.end,
		ShadowedCount:   params.end - params.start + 1,
		ShadowedTokens:  shadowedHeuristicTokens,
		Summary:         summaryRes.Summary,
		RawOutput:       summaryRes.RawOutput,
		Provider:        provider,
		Model:           model,
		MaxTokens:       maxTokens,
		Usage:           summaryRes.Usage,
		History:         replaced,
	}, nil
}

func measureRegionHistory(ctx context.Context, meter compaction.TokenMeter, params regionCompactParams, history []harness.Message) (compaction.HistoryMeasurement, error) {
	if contextual, ok := meter.(compaction.ContextualTokenMeter); ok {
		return contextual.MeasureRequest(ctx, compaction.MeasureInput{
			ThreadID:        params.threadID,
			Provider:        params.target.Provider,
			Model:           params.target.Model,
			APIBackend:      params.apiBackend,
			Effort:          params.effort,
			MaxOutputTokens: int64(params.reservedCompletionTokens),
			Tools:           params.tools,
			Prompt:          params.prompt,
			History:         history,
		})
	}
	return meter.MeasureHistory(params.prompt, history), nil
}

func newCompactionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "compaction-fallback"
	}
	return "cmp_" + hex.EncodeToString(raw[:])
}
