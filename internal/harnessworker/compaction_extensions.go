package harnessworker

import (
	"context"
	"fmt"
	"sync"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
)

const (
	compactionBasicPreStepPriority = 10
	imageOffloadExtensionPriority  = 50
	compactionBasicPriority        = 200
)

type compactionSummaryStore interface {
	SaveCompactionSummary(ctx context.Context, threadID cloudharness.ThreadID, summary string, upToOrder int64) error
}

type compactionEventPublisher interface {
	PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64) error
}

type workerCompactionRuntime struct {
	pruner       *pruner.Pruner
	imageOffload *imageoffload.Engine
	basic        *compactionbasic.Engine

	mu           sync.Mutex
	summaryEpoch map[cloudharness.ThreadID]int64
}

func (w *Worker) newCompactionRuntime() (*workerCompactionRuntime, error) {
	toolPruner, err := pruner.New(pruner.Config{})
	if err != nil {
		return nil, err
	}
	imgEngine := imageoffload.NewEngine(imageoffload.EngineOptions{
		Priority: imageOffloadExtensionPriority,
	})
	cfg := compactionbasic.Config{}
	if w != nil && w.compactionConfig != nil {
		cfg = *w.compactionConfig
	}
	rt := &workerCompactionRuntime{
		pruner:       toolPruner,
		imageOffload: imgEngine,
		summaryEpoch: make(map[cloudharness.ThreadID]int64),
	}
	basicEngine, err := compactionbasic.NewEngine(compactionbasic.Options{
		Priority:             compactionBasicPriority,
		PreStepPriority:      compactionBasicPreStepPriority,
		Config:               cfg,
		Pruner:               toolPruner,
		SummaryRecoverer:     imgEngine.RecoverSummaryError,
		Summarizer:           compactionbasic.SummarizerFunc(w.summarizeCompactionRegion),
		Meter:                newWorkerTokenMeter(),
		PostModelAutoCompact: true,
		OnWarn: func(ctx context.Context, targetKey, msg string, warnErr error) {
			if w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, msg, "target", targetKey, "error", warnErr)
			}
		},
		OnCompacted: func(ctx context.Context, event compactionbasic.CompactionEvent) {
			w.handleInStepCompacted(ctx, rt, event)
		},
	})
	if err != nil {
		return nil, err
	}
	rt.basic = basicEngine
	return rt, nil
}

func (r *workerCompactionRuntime) syncSummaryEpoch(threadID cloudharness.ThreadID, summaryUpTo *int64) {
	if r == nil || r.imageOffload == nil || threadID == "" {
		return
	}
	var seq int64
	if summaryUpTo != nil {
		seq = *summaryUpTo
	}
	r.mu.Lock()
	prev := r.summaryEpoch[threadID]
	changed := prev != seq
	r.summaryEpoch[threadID] = seq
	r.mu.Unlock()
	if changed {
		r.imageOffload.Reset(threadID)
	}
}

func (r *workerCompactionRuntime) recordSummaryEpoch(threadID cloudharness.ThreadID, upToSeq int64) {
	if r == nil || threadID == "" {
		return
	}
	r.mu.Lock()
	r.summaryEpoch[threadID] = upToSeq
	r.mu.Unlock()
}

func (r *workerCompactionRuntime) resetImageOffload(threadID cloudharness.ThreadID) {
	if r == nil || r.imageOffload == nil || threadID == "" {
		return
	}
	r.imageOffload.Reset(threadID)
}

func (w *Worker) syncImageOffloadEpoch(threadID cloudharness.ThreadID, summaryUpTo *int64) {
	if w == nil || w.compaction == nil {
		return
	}
	w.compaction.syncSummaryEpoch(threadID, summaryUpTo)
}

func (w *Worker) resetImageOffload(threadID cloudharness.ThreadID) {
	if w == nil || w.compaction == nil {
		return
	}
	w.compaction.resetImageOffload(threadID)
}

func (w *Worker) summarizeCompactionRegion(ctx context.Context, input compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
	scope, ok := stepScopeFromContext(ctx)
	if !ok || w == nil || w.directModels == nil {
		return compactionbasic.SummaryResult{}, compactionbasic.ErrNoSummaryModel
	}
	summaryMessages := compactionbasic.BuildSummarizationMessages(input.Messages)
	summaryPrompt := cloudharness.AssembledPrompt{System: input.SystemPrompt}
	if err := checkImageRequestBudget(scope.model, summaryPrompt, summaryMessages); err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	summaryCfg := scope.model
	summaryCfg.effort = ""
	summaryCfg.maxOutputTokens = effectiveCompactionMaxOutputTokens(scope.model.maxOutputTokens, int64(input.MaxTokens))

	client, call := w.directModels.NewClient(messages.DirectScope{
		OrganizationUUID:        scope.claim.Lease.Ref.OrganizationUUID,
		WorkspaceUUID:           scope.claim.Lease.Ref.WorkspaceUUID,
		PublicSessionUUID:       scope.claim.Lease.Ref.SessionUUID,
		PublicSessionExternalID: scope.claim.CodeSession.SessionExternalID,
		CodeSessionExternalID:   scope.claim.CodeSession.ExternalID,
		SelectedModel:           summaryCfg.selected,
	})
	model, err := w.languageModel(ctx, "compaction", summaryCfg, client)
	if err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	adapter := fantasyadapter.NewModel(model, nil).
		WithSystemPrompt(input.SystemPrompt).
		WithMaxOutputTokens(&summaryCfg.maxOutputTokens).
		WithAllowMaxTokens(true)
	completed, modelErr := adapter.Complete(ctx, summaryMessages)
	if modelErr != nil {
		if isRequestBodyTooLargeError(modelErr) && countRetainedHistoryImages(input.Messages) > 0 {
			return compactionbasic.SummaryResult{}, &imageoffload.RequiredError{
				Message:       modelErr.Error(),
				OffloadImages: 1,
			}
		}
		return compactionbasic.SummaryResult{}, modelErr
	}
	if facts, hasFacts := call.Facts(); hasFacts {
		if facts.ErrorType != "" {
			return compactionbasic.SummaryResult{}, fmt.Errorf("compaction summarization reported %s", facts.ErrorType)
		}
		completed.Usage = effectiveUsage(facts.Usage, completed.Usage)
	}
	if err := compactionbasic.ValidateSummaryText(completed.Message.Text); err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	return compactionbasic.SummaryResult{
		Summary:   completed.Message.Text,
		Provider:  input.Provider,
		Model:     input.Model,
		MaxTokens: int(summaryCfg.maxOutputTokens),
		Usage:     completed.Usage,
	}, nil
}

func effectiveCompactionMaxOutputTokens(modelLimit, requested int64) int64 {
	limit := modelLimit
	if limit <= 0 {
		limit = defaultMaxOutputTokens
	}
	if requested > 0 && requested < limit {
		return requested
	}
	return limit
}

func (w *Worker) handleInStepCompacted(ctx context.Context, rt *workerCompactionRuntime, event compactionbasic.CompactionEvent) {
	if w != nil && w.logger != nil {
		shadowedCount := 0
		if event.Result != nil {
			shadowedCount = event.Result.ShadowedCount
		}
		w.logger.InfoContext(ctx, "harness in-step compaction applied",
			"trigger", string(event.Trigger),
			"thread_id", string(event.ThreadID),
			"pruned_chars", event.Pruned.CharsRemoved,
			"shadowed_count", shadowedCount,
			"tokens_before", event.TokensBefore,
		)
	}
	if event.Result == nil {
		return
	}
	rt.resetImageOffload(event.ThreadID)
	scope, ok := stepScopeFromContext(ctx)
	if !ok {
		return
	}
	persisted := false
	if scope.summaryStore != nil && event.OriginalEnd >= 0 && event.OriginalEnd < len(scope.loadedSeqs) {
		upToSeq := scope.loadedSeqs[event.OriginalEnd]
		if upToSeq > 0 {
			framed := compaction.FrameSummary(event.Result.Summary)
			if err := scope.summaryStore.SaveCompactionSummary(ctx, event.ThreadID, framed, upToSeq); err != nil {
				if w != nil && w.logger != nil {
					w.logger.WarnContext(ctx, "persist harness in-step compaction summary failed",
						"thread_id", string(event.ThreadID),
						"up_to_seq", upToSeq,
						"error", err,
					)
				}
			} else {
				persisted = true
				rt.recordSummaryEpoch(event.ThreadID, upToSeq)
				if w != nil && w.historyCache != nil {
					w.historyCache.EvictThread(string(event.ThreadID))
				}
			}
		}
	}
	if persisted {
		w.publishInStepCompactedEvent(ctx, scope.claim, event.Result.CompactionID, event.TokensBefore)
	}
}

func (w *Worker) publishInStepCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64) {
	if w == nil || w.turnStarter == nil {
		return
	}
	publisher, ok := w.turnStarter.(compactionEventPublisher)
	if !ok {
		return
	}
	if err := publisher.PublishHarnessCompactedEvent(ctx, claim, compactionID, preCompactionTokens); err != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "publish harness in-step compaction event failed",
			"turn_id", claim.Lease.Ref.UUID,
			"compaction_id", compactionID,
			"error", err,
		)
	}
}
