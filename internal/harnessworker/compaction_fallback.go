package harnessworker

import (
	"context"
	"errors"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const compactionFallbackPolicy = "compaction_summary_fallback"

const fallbackInstruction = "Return a short, complete text checkpoint now. Prioritize the current goal, decisions, exact identifiers and next actions. Omit drafts, long quotes and repeated details. Do not call tools."

func fallbackHistory(history []cloudharness.Message) []cloudharness.Message {
	out := make([]cloudharness.Message, 0, len(history)+1)
	for _, msg := range history {
		if assistant, ok := msg.(cloudharness.AssistantMessage); ok {
			assistant.Blocks = slices.DeleteFunc(slices.Clone(assistant.Blocks), func(b cloudharness.AssistantBlock) bool {
				return b.Type == cloudharness.AssistantBlockTypeReasoning
			})
			if !assistant.HasContent() {
				continue
			}
			msg = assistant
		}
		out = append(out, msg)
	}
	if n := len(out); n > 0 {
		if last, ok := out[n-1].(cloudharness.UserMessage); ok && last.Source != nil && last.Source.Kind == cloudharness.MessageSourceCompactionInstruction {
			last.Text += "\n\n" + fallbackInstruction
			out[n-1] = last
			return out
		}
	}
	return append(out, cloudharness.UserMessage{Text: fallbackInstruction, Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionInstruction}})
}

func (w *Worker) finishCompactionFailure(ctx context.Context, spec compactionModelCall, facts codesessions.HarnessModelFacts, errType string, rejected bool) error {
	if !spec.standalone {
		return w.finishInStepCompactionRun(ctx, spec.direct, facts, errType)
	}
	if ctx.Err() != nil || !spec.direct.opened() {
		return nil
	}
	if facts.ErrorType == "" {
		facts.ErrorType = errType
	}
	final := codesessions.HarnessModelFinal{Facts: facts, TerminalError: spec.fallback}
	if rejected && !spec.fallback {
		final.DeferredRetry = &db.HarnessLLMRetryState{
			TurnUUID: spec.claim.Lease.Ref.UUID, TaskUUID: spec.claim.Task.UUID, StepNumber: spec.claim.StepNumber,
			Provider: spec.config.providerSlug(), PolicyKey: compactionFallbackPolicy, RetryID: spec.claim.Task.UUID, Retry: 1,
		}
	}
	return spec.direct.finish(ctx, final)
}

func (w *Worker) validateCompactionModelOutcome(ctx context.Context, spec compactionModelCall, completed cloudharness.ModelCompleted, facts codesessions.HarnessModelFacts, hasFacts bool) (compactionModelResult, error) {
	if hasFacts {
		completed.Usage = effectiveUsage(facts.Usage, completed.Usage)
	}
	summary, err := compactionbasic.SummaryText(completed)
	if err != nil {
		errType := "invalid_response"
		if errors.Is(err, compactionbasic.ErrTruncatedSummary) {
			errType = "compaction_truncated"
		}
		facts.ErrorType = errType
		finishErr := w.finishCompactionFailure(ctx, spec, facts, errType, true)
		retry := !spec.standalone && !spec.fallback && finishErr == nil && ctx.Err() == nil
		return compactionModelResult{facts: facts, retry: retry}, errors.Join(err, finishErr)
	}
	return compactionModelResult{summary: summary, output: completed.Message.ContentBlocks(), facts: facts, usage: completed.Usage}, nil
}
