package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func (w *Worker) executeCompaction(ctx context.Context, claim db.HarnessTurnClaim, token string) error {
	threadID := cloudharness.ThreadID(claim.Lease.Ref.SessionUUID)
	if claim.Subagent != nil {
		threadID = cloudharness.ThreadID(claim.Subagent.UUID)
	}
	history, _, _, err := w.database.HarnessConversation(claim.Lease).LoadHistoryWithAncestors(ctx, threadID)
	if err != nil {
		return err
	}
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
	session, err := w.loadHarnessSession(ctx, claim.Lease.Ref)
	if err != nil {
		return err
	}
	modelCfg, err := resolveModelConfig(claim, session.AgentSnapshot, catalog)
	if err != nil {
		return err
	}
	history, err = w.resolveHistoryMedia(ctx, claim.Lease.Ref.WorkspaceUUID, history)
	if err != nil {
		return err
	}
	return w.runCompactionStream(ctx, claim, token, modelCfg, history)
}

func (w *Worker) compactionModel(ctx context.Context, turnID, token string, config modelConfig, client *http.Client) (*fantasyadapter.FantasyModel, error) {
	model, err := w.languageModel(ctx, turnID, token, "compaction", config, client)
	if err != nil {
		return nil, err
	}
	return fantasyadapter.NewModel(model, nil).
		WithSystemPrompt(config.prompt).
		WithMaxOutputTokens(&config.maxOutputTokens).
		WithAllowMaxTokens(true), nil
}

func (w *Worker) runCompactionStream(ctx context.Context, claim db.HarnessTurnClaim, token string, config modelConfig, history []cloudharness.Message) error {
	events := w.startModelEventStream(ctx, claim, token)
	defer events.close()

	model, err := w.compactionModel(ctx, claim.Lease.Ref.UUID, token, config, events.client)
	if err != nil {
		return errors.Join(err, events.abort())
	}
	result, modelErr := model.Complete(ctx, history)
	facts, factsErr := events.capture.facts()
	if factsErr != nil {
		facts = codesessions.HarnessModelFacts{EndedAt: time.Now().UTC().Truncate(time.Microsecond), ErrorType: "incomplete_response"}
	}
	var openErr error
	if events.opened() {
		openErr = events.capture.open()
	}
	if err := errors.Join(modelErr, openErr, factsErr); err != nil {
		if ctx.Err() != nil || !events.opened() {
			if ctx.Err() != nil {
				events.cancelEvents()
			}
			return fmt.Errorf("harness compaction stream: %w", errors.Join(err, events.abort()))
		}
		if facts.ErrorType == "" {
			facts.ErrorType = "invalid_response"
		}
		finishErr := events.finishAndWait(codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(err, finishErr))
	}
	if facts.ErrorType != "" {
		finishErr := events.finishAndWait(codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(fmt.Errorf("model gateway reported %s", facts.ErrorType), finishErr))
	}
	if result.Message.Text == "" {
		facts.ErrorType = "invalid_response"
		finishErr := events.finishAndWait(codesessions.HarnessModelFinal{Facts: facts})
		return fmt.Errorf("harness compaction stream: %w", errors.Join(errors.New("compaction summary is empty"), finishErr))
	}
	if err := events.finishAndWait(codesessions.HarnessModelFinal{
		Facts:   facts,
		Next:    codesessions.HarnessModelCompacted,
		Summary: result.Message.Text,
	}); err != nil {
		return fmt.Errorf("harness compaction stream: %w", err)
	}
	return nil
}

func stepUsedTokens(facts codesessions.ModelRequestUsage, stream *cloudharness.Usage, estimatedInput, estimatedOutput int64) int64 {
	if usage := usageFromModelFacts(facts); usage != nil {
		return cloudharness.StepContextTokens(usage, estimatedInput, estimatedOutput)
	}
	return cloudharness.StepContextTokens(stream, estimatedInput, estimatedOutput)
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
