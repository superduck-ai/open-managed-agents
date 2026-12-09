package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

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
	history = append(history, cloudharness.UserMessage{Text: codesessions.HarnessSummaryUserPrompt() + "\n\n" + summaryPrompt})
	catalog, err := llmproviders.LoadCatalog(ctx, w.database, claim.Lease.Ref.OrganizationUUID)
	if err != nil {
		return fmt.Errorf("load harness model catalog: %w", err)
	}
	session, err := w.resolveClaimSession(ctx, claim)
	if err != nil {
		return err
	}
	modelCfg, err := resolveModelConfig(claim, session.AgentSnapshot, catalog)
	if err != nil {
		return err
	}
	pipeline, err := w.stepPipeline()
	if err != nil {
		return err
	}
	stateStore := w.database.HarnessState(claim.Lease)
	w.hydrateImageOffloads(ctx, stateStore, threadID, loaded.SummaryUpTo, loaded.MessageSeqs)
	compactionCtx := withStepScope(ctx, stepScope{
		session:      session,
		claim:        claim,
		model:        modelCfg,
		offloadStore: stateStore,
		loadedSeqs:   loaded.MessageSeqs,
	})
	history, err = pipeline.ProjectHistory(compactionCtx, cloudharness.HistoryProjectionInput{
		ThreadID:   threadID,
		ModelID:    modelCfg.id,
		Compaction: true,
	}, history)
	if err != nil {
		return err
	}
	assembledPrompt, err := w.assemblePrompt(compactionCtx, threadID, modelCfg, true)
	if err != nil {
		return err
	}
	history = offloadImagesToFitBudget(modelCfg, assembledPrompt, history)
	if modelSupportsImages(modelCfg) {
		history, err = w.resolveHistoryMedia(compactionCtx, claim.Lease.Ref.WorkspaceUUID, claim.Lease.Ref.SessionUUID, history)
		if err != nil {
			return err
		}
	}
	if err := w.runCompactionStream(compactionCtx, claim, modelCfg, history); err != nil {
		return err
	}
	if len(loaded.MessageSeqs) > 0 {
		maxSeq := loaded.MessageSeqs[len(loaded.MessageSeqs)-1]
		if maxSeq > 0 {
			_ = stateStore.PruneImageOffloadsUpTo(ctx, threadID, maxSeq)
		}
	}
	w.resetImageOffload(threadID)
	return nil
}

func (w *Worker) compactionModel(ctx context.Context, threadID cloudharness.ThreadID, config modelConfig, client *http.Client) (*fantasyadapter.FantasyModel, error) {
	prompt, err := w.assemblePrompt(ctx, threadID, config, true)
	if err != nil {
		return nil, err
	}
	model, err := w.languageModel(ctx, "compaction", config, client)
	if err != nil {
		return nil, err
	}
	return fantasyadapter.NewModel(model, nil).
		WithSystemPrompt(prompt.System).
		WithRuntimeReminder(prompt.RuntimeReminder).
		WithMaxOutputTokens(&config.maxOutputTokens).
		WithAllowMaxTokens(true), nil
}

func (w *Worker) runCompactionStream(ctx context.Context, claim db.HarnessTurnClaim, config modelConfig, history []cloudharness.Message) error {
	direct, err := w.beginDirectCall(claim, config, true)
	if err != nil {
		return err
	}
	defer direct.closeIfUnfinished(ctx)

	threadID := cloudharness.ThreadID(claim.Lease.Ref.EffectiveThreadUUID())
	model, err := w.compactionModel(ctx, threadID, config, direct.client)
	if err != nil {
		return err
	}
	result, modelErr := model.Complete(ctx, history)
	facts, hasFacts := direct.facts()
	if !hasFacts {
		facts = codesessions.HarnessModelFacts{EndedAt: time.Now().UTC().Truncate(time.Microsecond), ErrorType: "incomplete_response"}
	}
	if modelErr != nil || !hasFacts {
		cause := modelErr
		if cause == nil {
			cause = errors.New("model upstream did not return completion facts")
		}
		if ctx.Err() != nil || !direct.opened() {
			return fmt.Errorf("harness compaction stream: %w", cause)
		}
		if facts.ErrorType == "" {
			facts.ErrorType = "invalid_response"
		}
		finishErr := direct.finish(ctx, codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(cause, finishErr))
	}
	if facts.ErrorType != "" {
		finishErr := direct.finish(ctx, codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(fmt.Errorf("model gateway reported %s", facts.ErrorType), finishErr))
	}
	if result.Message.Text == "" {
		facts.ErrorType = "invalid_response"
		finishErr := direct.finish(ctx, codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(errors.New("compaction summary is empty"), finishErr))
	}
	if err := direct.finish(ctx, codesessions.HarnessModelFinal{
		Facts:   facts,
		Next:    codesessions.HarnessModelCompacted,
		Summary: result.Message.Text,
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
