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
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
)

const (
	imageOffloadPreStepPriority    = 5
	compactionBasicPreStepPriority = 10
	imageOffloadExtensionPriority  = 50
	compactionBasicPriority        = 200
)

type compactionSummaryStore interface {
	SaveCompactionSummary(ctx context.Context, threadID cloudharness.ThreadID, summary string, upToOrder int64) error
}

type imageOffloadStateStore interface {
	GetImageOffloads(ctx context.Context, threadID cloudharness.ThreadID) ([]db.HarnessImageOffloadTarget, error)
	RecordImageOffloads(ctx context.Context, threadID cloudharness.ThreadID, targets []db.HarnessImageOffloadTarget) error
	PruneImageOffloadsUpTo(ctx context.Context, threadID cloudharness.ThreadID, upToSeq int64) error
}

type stepStateStore interface {
	GetStepState(ctx context.Context, threadID cloudharness.ThreadID) (db.HarnessStepState, error)
}

type compactionEventPublisher interface {
	PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64) error
}

type workerCompactionRuntime struct {
	tokenMeter   *tokenmeter.Meter
	pruner       *pruner.Pruner
	imageOffload *imageoffload.Engine
	basic        *compactionbasic.Engine

	mu           sync.Mutex
	summaryEpoch map[cloudharness.ThreadID]int64
}

type compactionTokenMeterAdapter struct {
	meter *tokenmeter.Meter
}

func (a compactionTokenMeterAdapter) MeasureHistory(prompt cloudharness.AssembledPrompt, history []cloudharness.Message) compaction.HistoryMeasurement {
	m, err := a.meter.Measure(context.Background(), tokenmeter.MeasureRequest{
		Prompt:  prompt,
		History: history,
	})
	if err != nil {
		return compaction.DefaultTokenMeter{}.MeasureHistory(prompt, history)
	}
	return toCompactionMeasurement(m)
}

func (a compactionTokenMeterAdapter) EstimateMessage(msg cloudharness.Message) int64 {
	return a.meter.EstimateMessage(msg)
}

func (a compactionTokenMeterAdapter) MeasureRequest(ctx context.Context, input compaction.MeasureInput) (compaction.HistoryMeasurement, error) {
	m, err := a.meter.Measure(ctx, tokenmeter.MeasureRequest{
		ThreadID: input.ThreadID,
		Envelope: tokenmeter.RequestEnvelope{
			Provider:        input.Provider,
			Model:           input.Model,
			APIBackend:      input.APIBackend,
			Effort:          input.Effort,
			MaxOutputTokens: input.MaxOutputTokens,
			Tools:           input.Tools,
		},
		Prompt:  input.Prompt,
		History: input.History,
	})
	if err != nil {
		return compaction.HistoryMeasurement{}, err
	}
	return toCompactionMeasurement(m), nil
}

func toCompactionMeasurement(m tokenmeter.Measurement) compaction.HistoryMeasurement {
	msgTokens := make([]int64, len(m.Nodes))
	heuristicTokens := make([]int64, len(m.Nodes))
	for i, node := range m.Nodes {
		msgTokens[i] = node.Tokens
		heuristicTokens[i] = node.HeuristicTokens
	}
	return compaction.HistoryMeasurement{
		TotalTokens:            m.TotalTokens,
		MessageTokens:          msgTokens,
		MessageHeuristicTokens: heuristicTokens,
	}
}

func (w *Worker) newCompactionRuntime() (*workerCompactionRuntime, error) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(ctx context.Context, _ tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			if scope, ok := stepScopeFromContext(ctx); ok {
				return tokenmeter.RoutePricing{Images: imageRequestPricingForModel(scope.model)}
			}
			return tokenmeter.RoutePricing{Images: imageRequestPricingForModel(modelConfig{})}
		},
	})
	meterAdapter := compactionTokenMeterAdapter{meter: meter}
	toolPruner, err := pruner.New(pruner.Config{})
	if err != nil {
		return nil, err
	}
	toolPruner.WithMeter(meterAdapter)
	imgEngine := imageoffload.NewEngine(imageoffload.EngineOptions{
		Priority:        imageOffloadExtensionPriority,
		PreStepPriority: imageOffloadPreStepPriority,
		OnDecision: func(ctx context.Context, threadID cloudharness.ThreadID, decision imageoffload.Decision) {
			w.persistImageOffloadDecision(ctx, threadID, decision)
		},
	})
	cfg := compactionbasic.Config{}
	if w != nil && w.compactionConfig != nil {
		cfg = *w.compactionConfig
	}
	rt := &workerCompactionRuntime{
		tokenMeter:   meter,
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
		Meter:                meterAdapter,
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

func (w *Worker) hydrateStepState(
	ctx context.Context,
	store stepStateStore,
	threadID cloudharness.ThreadID,
	summaryUpTo *int64,
	loadedSeqs []int64,
) {
	if w == nil || threadID == "" {
		return
	}
	if w.compaction == nil {
		_, _ = w.stepPipeline()
	}
	w.syncImageOffloadEpoch(threadID, summaryUpTo)
	if w.compaction == nil || store == nil {
		return
	}
	state, err := store.GetStepState(ctx, threadID)
	if err != nil {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "load persisted harness step state failed", "thread_id", string(threadID), "error", err)
		}
		return
	}
	w.applyHydratedImageOffloads(threadID, loadedSeqs, state.ImageOffloads)
	if w.compaction.tokenMeter != nil {
		w.compaction.tokenMeter.HydrateAnchor(threadID, dbToTokenAnchor(state.TokenAnchor))
	}
}

func (w *Worker) hydrateImageOffloads(
	ctx context.Context,
	store imageOffloadStateStore,
	threadID cloudharness.ThreadID,
	summaryUpTo *int64,
	loadedSeqs []int64,
) {
	if w == nil {
		return
	}
	if w.compaction == nil {
		_, _ = w.stepPipeline()
	}
	w.syncImageOffloadEpoch(threadID, summaryUpTo)
	if w.compaction == nil || w.compaction.imageOffload == nil || store == nil || len(loadedSeqs) == 0 {
		return
	}
	persisted, err := store.GetImageOffloads(ctx, threadID)
	if err != nil {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "load persisted harness image offloads failed", "thread_id", string(threadID), "error", err)
		}
		return
	}
	w.applyHydratedImageOffloads(threadID, loadedSeqs, persisted)
}

func (w *Worker) applyHydratedImageOffloads(threadID cloudharness.ThreadID, loadedSeqs []int64, persisted []db.HarnessImageOffloadTarget) {
	if w == nil || w.compaction == nil || w.compaction.imageOffload == nil || len(loadedSeqs) == 0 || len(persisted) == 0 {
		return
	}
	seqToIdx := make(map[int64]int, len(loadedSeqs))
	for idx, seq := range loadedSeqs {
		if seq > 0 {
			seqToIdx[seq] = idx
		}
	}
	targets := make([]imageoffload.Target, 0, len(persisted))
	for _, item := range persisted {
		if idx, ok := seqToIdx[item.MessageSeq]; ok && len(item.ImageIndexes) > 0 {
			targets = append(targets, imageoffload.Target{
				MessageIndex: idx,
				ImageIndexes: item.ImageIndexes,
			})
		}
	}
	if len(targets) == 0 {
		return
	}
	w.compaction.imageOffload.ReplaceRecorded(threadID, []imageoffload.Decision{{Targets: targets}})
}

func (w *Worker) persistImageOffloadDecision(ctx context.Context, threadID cloudharness.ThreadID, decision imageoffload.Decision) {
	scope, ok := stepScopeFromContext(ctx)
	if !ok || scope.offloadStore == nil || len(scope.loadedSeqs) == 0 || len(decision.Targets) == 0 {
		return
	}
	dbTargets := make([]db.HarnessImageOffloadTarget, 0, len(decision.Targets))
	for _, target := range decision.Targets {
		if target.MessageIndex < 0 || target.MessageIndex >= len(scope.loadedSeqs) {
			continue
		}
		seq := scope.loadedSeqs[target.MessageIndex]
		if seq <= 0 || len(target.ImageIndexes) == 0 {
			continue
		}
		dbTargets = append(dbTargets, db.HarnessImageOffloadTarget{
			MessageSeq:   seq,
			ImageIndexes: target.ImageIndexes,
		})
	}
	if len(dbTargets) == 0 {
		return
	}
	if err := scope.offloadStore.RecordImageOffloads(ctx, threadID, dbTargets); err != nil && w != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "persist harness image offload decision failed", "thread_id", string(threadID), "error", err)
	}
}

func (w *Worker) currentTokenAnchor(threadID cloudharness.ThreadID) *db.HarnessTokenAnchor {
	if w == nil || w.compaction == nil || w.compaction.tokenMeter == nil || threadID == "" {
		return nil
	}
	anchor, ok := w.compaction.tokenMeter.Anchor(threadID)
	if !ok {
		return nil
	}
	return tokenAnchorToDB(anchor)
}

func (w *Worker) resetLocalTokenAnchor(threadID cloudharness.ThreadID) {
	if w != nil && w.compaction != nil && w.compaction.tokenMeter != nil {
		w.compaction.tokenMeter.ResetThread(threadID)
	}
}

func dbToTokenAnchor(src *db.HarnessTokenAnchor) *tokenmeter.Anchor {
	if src == nil || src.EnvelopeDigest == "" {
		return nil
	}
	anchor := &tokenmeter.Anchor{
		EnvelopeDigest:      src.EnvelopeDigest,
		AnchorSurfaceTokens: src.AnchorSurfaceTokens,
		AnchorToolsTokens:   src.AnchorToolsTokens,
	}
	if src.HasUsage {
		anchor.Usage = &cloudharness.Usage{
			InputTokens:         src.InputTokens,
			OutputTokens:        src.OutputTokens,
			CachedInputTokens:   src.CachedInputTokens,
			CacheCreationTokens: src.CacheCreationTokens,
		}
	}
	return anchor
}

func tokenAnchorToDB(src tokenmeter.Anchor) *db.HarnessTokenAnchor {
	if src.EnvelopeDigest == "" {
		return nil
	}
	out := &db.HarnessTokenAnchor{
		EnvelopeDigest:      src.EnvelopeDigest,
		AnchorSurfaceTokens: src.AnchorSurfaceTokens,
		AnchorToolsTokens:   src.AnchorToolsTokens,
	}
	if src.Usage != nil && !cloudharness.UsageIsZero(*src.Usage) {
		out.HasUsage = true
		out.InputTokens = src.Usage.InputTokens
		out.OutputTokens = src.Usage.OutputTokens
		out.CachedInputTokens = src.Usage.CachedInputTokens
		out.CacheCreationTokens = src.Usage.CacheCreationTokens
	}
	return out
}

func (w *Worker) summarizeCompactionRegion(ctx context.Context, input compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
	scope, ok := stepScopeFromContext(ctx)
	if !ok || w == nil || w.directModels == nil {
		return compactionbasic.SummaryResult{}, compactionbasic.ErrNoSummaryModel
	}
	summaryMessages := compactionbasic.BuildSummarizationMessages(input.Messages)
	summaryPrompt := cloudharness.AssembledPrompt{System: input.SystemPrompt}
	if !modelSupportsImages(scope.model) {
		summaryMessages = imageoffload.ProjectTextOnlyImages(summaryMessages, "")
	} else {
		if err := checkImageRequestBudget(scope.model, summaryPrompt, summaryMessages); err != nil {
			return compactionbasic.SummaryResult{}, err
		}
		var err error
		summaryMessages, err = w.resolveHistoryMedia(ctx, scope.claim.Lease.Ref.WorkspaceUUID, scope.claim.Lease.Ref.SessionUUID, summaryMessages)
		if err != nil {
			return compactionbasic.SummaryResult{}, err
		}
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
				if scope.offloadStore != nil {
					if pruneErr := scope.offloadStore.PruneImageOffloadsUpTo(ctx, event.ThreadID, upToSeq); pruneErr != nil && w != nil && w.logger != nil {
						w.logger.WarnContext(ctx, "prune harness image offloads after compaction failed",
							"thread_id", string(event.ThreadID),
							"up_to_seq", upToSeq,
							"error", pruneErr,
						)
					}
				}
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
