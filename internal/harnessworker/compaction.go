package harnessworker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
)

type compactionModelCall struct {
	claim              db.HarnessTurnClaim
	session            db.Session
	config             modelConfig
	prompt             cloudharness.AssembledPrompt
	tools              []cloudharness.ToolSchema
	history            []cloudharness.Message
	purpose            string
	client             *http.Client
	call               *messages.DirectCall
	direct             *directModelRun
	imageOffloadSource []cloudharness.Message
	standalone         bool
	fallback           bool
}

type compactionModelResult struct {
	retry   bool
	summary string
	output  []cloudharness.AssistantBlock
	facts   codesessions.HarnessModelFacts
	usage   *cloudharness.Usage
}

func (w *Worker) executeCompaction(ctx context.Context, claim db.HarnessTurnClaim) error {
	threadID := cloudharness.ThreadID(claim.Lease.Ref.SessionUUID)
	if claim.Subagent != nil {
		threadID = cloudharness.ThreadID(claim.Subagent.UUID)
	}
	conversation := w.database.HarnessConversation(claim.Lease)
	loaded, err := w.loadThreadHistory(ctx, conversation, claim, threadID)
	if err != nil {
		return err
	}
	history := loaded.Messages
	if len(history) == 0 {
		return errors.New("harness compaction has no history to summarize")
	}
	summaryPrompt, err := codesessions.HarnessSummaryPrompt()
	if err != nil {
		return err
	}
	history = append(history, cloudharness.UserMessage{
		Text:   codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt,
		Source: &cloudharness.UserMessageSource{Kind: cloudharness.MessageSourceCompactionInstruction},
	})
	session, err := w.resolveClaimSession(ctx, claim)
	if err != nil {
		return err
	}
	catalog, modelCfg, err := w.loadModelCatalogAndConfig(ctx, claim, session.AgentSnapshot)
	if err != nil {
		return fmt.Errorf("load harness model catalog: %w", err)
	}
	ctx = llmproviders.WithCatalog(ctx, claim.Lease.Ref.OrganizationUUID, catalog)
	step, err := w.newStepExecution(ctx, stepParams{
		session:        session,
		claim:          claim,
		model:          modelCfg,
		loadedIDs:      loaded.MessageIDs,
		loadedSeqs:     loaded.MessageSeqs,
		offloadStore:   conversation,
		toolPruneStore: conversation,
	})
	if err != nil {
		return err
	}
	compactionCtx := withClaimTraceContext(ctx, claim.TraceAnchor)
	history, err = step.pipeline.ProjectHistory(compactionCtx, cloudharness.HistoryProjectionInput{
		ThreadID:   threadID,
		ModelID:    modelCfg.id,
		Compaction: true,
	}, history)
	if err != nil {
		return err
	}
	assembledPrompt, err := step.assemblePrompt(compactionCtx, threadID, true)
	if err != nil {
		return err
	}
	if prefix := w.resolveCompactionPrefix(threadID, history); len(prefix.tools) == 0 {
		if toolStep, _, toolErr := w.buildToolStep(compactionCtx, session, claim); toolErr == nil && toolStep != nil {
			system := prefix.system
			if system == "" {
				system = assembledPrompt.System
			}
			w.recordThreadPrefix(threadID, system, toolStep.Schemas())
		}
	}
	history = offloadImagesToFitBudget(modelCfg, assembledPrompt, history)
	if modelSupportsImages(modelCfg) {
		history, err = w.resolveHistoryMedia(compactionCtx, claim.Lease.Ref.WorkspaceUUID, claim.Lease.Ref.SessionUUID, history)
		if err != nil {
			return err
		}
	}
	startedAt := w.now().UTC()
	err = w.runCompactionStream(compactionCtx, step, claim, session, modelCfg, history, loaded.TailSeq)
	w.emitCompactionSpan(compactionCtx, claim, session, startedAt, w.now().UTC(), err)
	return err
}

func (w *Worker) newCompactionRetryPipeline() (*cloudharness.StepPipeline, error) {
	var policy *llm.RetryPolicy
	if w != nil {
		policy = w.llmRetryPolicy
	}
	retryExt, err := llmretry.New(llmretry.Options{
		Priority:       llmRetryPriority,
		Policy:         policy,
		InlineMaxDelay: w.effectiveLLMRetryInlineMaxDelay(),
		Now:            w.now,
		OnRetryScheduled: func(ctx context.Context, event llmretry.RetryEvent) {
			if w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, "harness compaction model request retry scheduled",
					"thread_id", string(event.ThreadID),
					"provider", event.Provider,
					"model", event.ModelID,
					"retry_id", event.RetryID,
					"retry", event.Retry,
					"max_retries", event.MaxRetries,
					"delay_ms", event.Delay.Milliseconds(),
					"error_code", string(event.Failure.Code),
					"http_status", event.Failure.Status,
					"request_id", event.Failure.RequestID,
				)
			}
		},
	})
	if err != nil {
		return nil, err
	}
	return cloudharness.NewExtensionBuilder().Use(retryExt).Build()
}

func (w *Worker) executeCompactionModelCall(ctx context.Context, spec compactionModelCall) (compactionModelResult, error) {
	threadID := cloudharness.ThreadID(spec.claim.Lease.Ref.EffectiveThreadUUID())
	session := spec.session
	if session.UUID == "" {
		session = spec.claim.Session
	}
	retryPipeline, err := w.newCompactionRetryPipeline()
	if err != nil {
		return compactionModelResult{}, err
	}
	if spec.fallback {
		spec.tools = nil
		spec.history = fallbackHistory(spec.history)
	}
	callReq := w.buildCallRequest(spec.config, spec.prompt, spec.tools, spec.client, "compaction", true)
	callReq.DisableReasoning = spec.fallback && !slices.Contains(w.inheritSummaryEffort, spec.config.id)
	callReq.ThreadID = string(threadID)
	callReq.History = spec.history

	var facts codesessions.HarnessModelFacts
	var hasFacts bool
	outcome, execErr := retryPipeline.ExecuteModel(ctx, cloudharness.ModelExecutionInput{
		ThreadID:                 threadID,
		Provider:                 spec.config.providerSlug(),
		ModelID:                  spec.config.id,
		APIBackend:               spec.config.apiBackend,
		Effort:                   spec.config.effort,
		ContextWindow:            spec.config.contextWindow,
		ReservedCompletionTokens: spec.config.maxOutputTokens,
		Tools:                    spec.tools,
		Prompt:                   spec.prompt,
		History:                  spec.history,
	}, func(attemptCtx context.Context, _ cloudharness.ModelRequest) (cloudharness.ModelAttemptResult, error) {
		attemptCtx = messages.WithPromptContext(attemptCtx, messages.PromptContext{Compaction: true})
		completed, modelErr := w.effectiveLLMCaller().Complete(attemptCtx, callReq)
		if spec.direct != nil && spec.direct.admissionErr != nil {
			return cloudharness.ModelAttemptResult{AdmissionDenied: true}, spec.direct.admissionErr
		}
		attemptFacts, attemptHasFacts := spec.call.Facts()
		if !attemptHasFacts {
			attemptFacts = codesessions.HarnessModelFacts{
				EndedAt:   w.now().UTC().Truncate(time.Microsecond),
				ErrorType: "incomplete_response",
			}
		}
		facts, hasFacts = attemptFacts, attemptHasFacts
		if modelErr == nil && attemptHasFacts && attemptFacts.ErrorType != "" {
			modelErr = fmt.Errorf("model gateway reported %s", attemptFacts.ErrorType)
		}
		if modelErr == nil && spec.direct != nil && !attemptHasFacts {
			modelErr = errors.New("model upstream did not return completion facts")
		}
		if modelErr != nil {
			w.emitCompactionModelSpan(attemptCtx, spec.claim, session, spec.config, spec.purpose, attemptFacts, completed.Usage, modelErr)
			return cloudharness.ModelAttemptResult{
				ErrorType:          cmp.Or(attemptFacts.ErrorType, string(llm.CodeOf(modelErr))),
				RequiresSettlement: requiresAttemptSettlement(attemptFacts),
			}, modelErr
		}
		return cloudharness.ModelAttemptResult{Completed: completed}, nil
	})
	if spec.direct != nil && spec.direct.admissionErr != nil {
		return compactionModelResult{}, spec.direct.admissionFailure(ctx)
	}
	if execErr != nil {
		return compactionModelResult{}, w.handleCompactionCallError(ctx, spec, facts, hasFacts, execErr)
	}
	result, err := w.validateCompactionModelOutcome(ctx, spec, outcome.Completed, facts, hasFacts)
	w.emitCompactionModelSpan(ctx, spec.claim, session, spec.config, spec.purpose, result.facts, outcome.Completed.Usage, err)
	return result, err
}

func (w *Worker) handleCompactionCallError(
	ctx context.Context,
	spec compactionModelCall,
	facts codesessions.HarnessModelFacts,
	hasFacts bool,
	execErr error,
) error {
	err := execErr
	if !spec.standalone {
		var deferred *llmretry.DeferredRetryError
		if errors.As(execErr, &deferred) && deferred.Cause != nil {
			err = deferred.Cause
		}
	}
	defaultErrType := ""
	if !hasFacts {
		defaultErrType = "incomplete_response"
	} else if facts.ErrorType == "" {
		defaultErrType = "invalid_response"
	}
	finishErr := w.finishCompactionFailure(ctx, spec, facts, defaultErrType, false)
	if len(spec.imageOffloadSource) > 0 && isRequestBodyTooLargeError(err) && countRetainedHistoryImages(spec.imageOffloadSource) > 0 {
		return &imageoffload.RequiredError{
			Message:       errors.Join(err, finishErr).Error(),
			OffloadImages: 1,
		}
	}
	return errors.Join(err, finishErr)
}

func (w *Worker) runCompactionStream(ctx context.Context, step *stepExecution, claim db.HarnessTurnClaim, session db.Session, config modelConfig, history []cloudharness.Message, throughSeq int64) error {
	watcher := controlWatcherFromContext(ctx)
	direct, err := w.beginDirectCall(claim, config, true)
	if err != nil {
		return err
	}
	defer func() {
		if !watcher.cancelled() {
			direct.closeIfUnfinished(ctx)
		}
	}()

	threadID := cloudharness.ThreadID(claim.Lease.Ref.EffectiveThreadUUID())
	cachedPrefix := w.resolveCompactionPrefix(threadID, history)
	var prompt cloudharness.AssembledPrompt
	if step != nil {
		prompt, err = step.assemblePrompt(ctx, threadID, true)
	} else {
		prompt, err = w.assemblePrompt(ctx, threadID, config, true)
	}
	if err != nil {
		return err
	}
	if cachedPrefix.system != "" {
		prompt.System = cachedPrefix.system
	}
	res, err := w.executeCompactionModelCall(ctx, compactionModelCall{
		claim:      claim,
		session:    session,
		config:     config,
		prompt:     prompt,
		tools:      cachedPrefix.tools,
		history:    history,
		purpose:    "compaction",
		client:     direct.client,
		call:       direct.call,
		direct:     direct,
		standalone: true,
		fallback:   claim.LLMRetry != nil && claim.LLMRetry.PolicyKey == compactionFallbackPolicy,
	})
	if err != nil {
		return fmt.Errorf("harness compaction stream: %w", err)
	}
	if err := direct.finish(ctx, codesessions.HarnessModelFinal{
		Facts:               res.facts,
		Next:                codesessions.HarnessModelCompacted,
		Summary:             res.summary,
		SummaryModel:        cloudharness.NewSummaryModel(config.providerSlug(), config.id, config.maxOutputTokens, res.usage, res.output),
		CompactedThroughSeq: throughSeq,
	}); err != nil {
		return fmt.Errorf("harness compaction stream: %w", err)
	}
	return nil
}

func usageFromModelFacts(usage codesessions.ModelRequestUsage) *cloudharness.Usage {
	result := cloudharness.Usage{
		InputTokens:         int64Value(usage.InputTokens),
		OutputTokens:        int64Value(usage.OutputTokens),
		CachedInputTokens:   int64Value(usage.CacheReadInputTokens),
		CacheCreationTokens: int64Value(usage.CacheCreationInputTokens),
	}
	if cloudharness.UsageIsZero(result) {
		return nil
	}
	return &result
}

func int64Value(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
