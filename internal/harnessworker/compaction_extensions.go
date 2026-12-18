package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messages"
)

const (
	imageOffloadPreStepPriority    = 5
	toolPrunePreStepPriority       = 6
	compactionBasicPreStepPriority = 10
	imageOffloadExtensionPriority  = 50
	toolPruneExtensionPriority     = 55
	compactionBasicPriority        = 200
	defaultSummaryEpochMaxThreads  = 4096
)

type compactionSummaryStore interface {
	LoadLatestCompactionSummaryUpTo(context.Context, cloudharness.ThreadID, *int64) (*cloudharness.CompactionSummary, error)
}

type imageOffloadStateStore interface {
	GetImageOffloads(ctx context.Context, threadID cloudharness.ThreadID) ([]db.HarnessImageOffloadTarget, error)
	RecordImageOffloads(ctx context.Context, threadID cloudharness.ThreadID, targets []db.HarnessImageOffloadTarget) error
	PruneImageOffloadsUpTo(ctx context.Context, threadID cloudharness.ThreadID, upToSeq int64) error
}

type toolPruneStateStore interface {
	RecordToolPrunes(ctx context.Context, threadID cloudharness.ThreadID, targets []db.HarnessToolPruneTarget) error
}

type compactionProjectionStore interface {
	ApplyCompactionProjections(ctx context.Context, threadID cloudharness.ThreadID, addedToolPrunes []db.HarnessToolPruneTarget, upToSeq int64) error
}

type stepStateStore interface {
	GetStepState(ctx context.Context, threadID cloudharness.ThreadID) (db.HarnessStepState, error)
}

type compactionEventPublisher interface {
	PublishHarnessCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64, summary *db.HarnessStepSummary) error
}

type workerCompactionRuntime struct {
	tokenMeter   *tokenmeter.Meter
	pruner       *pruner.Pruner
	toolPrune    *pruner.ProjectionEngine
	imageOffload *imageoffload.Engine
	basic        *compactionbasic.Engine

	mu           sync.Mutex
	summaryEpoch *lru.Cache[cloudharness.ThreadID, int64]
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

func (a compactionTokenMeterAdapter) ResetThread(threadID cloudharness.ThreadID) {
	a.meter.ResetThread(threadID)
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
	toolPruneEngine := pruner.NewProjectionEngine(pruner.ProjectionOptions{
		Priority:        toolPruneExtensionPriority,
		PreStepPriority: toolPrunePreStepPriority,
	})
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
		toolPrune:    toolPruneEngine,
		imageOffload: imgEngine,
		summaryEpoch: newSummaryEpochCache(),
	}
	basicEngine, err := compactionbasic.NewEngine(compactionbasic.Options{
		Priority:             compactionBasicPriority,
		PreStepPriority:      compactionBasicPreStepPriority,
		Config:               cfg,
		Pruner:               toolPruner,
		SummaryRecoverer:     imgEngine.RecoverSummaryError,
		Summarizer:           compactionbasic.SummarizerFunc(w.summarizeCompactionRegion),
		Meter:                meterAdapter,
		PostModelAutoCompact: false,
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

func newSummaryEpochCache() *lru.Cache[cloudharness.ThreadID, int64] {
	cache, err := lru.New[cloudharness.ThreadID, int64](defaultSummaryEpochMaxThreads)
	if err != nil {
		panic(fmt.Sprintf("create summary epoch cache: %v", err))
	}
	return cache
}

func (r *workerCompactionRuntime) ensureSummaryEpochLocked() *lru.Cache[cloudharness.ThreadID, int64] {
	if r.summaryEpoch == nil {
		r.summaryEpoch = newSummaryEpochCache()
	}
	return r.summaryEpoch
}

func (r *workerCompactionRuntime) syncSummaryEpoch(threadID cloudharness.ThreadID, summaryUpTo *int64) {
	if r == nil || threadID == "" {
		return
	}
	var seq int64
	if summaryUpTo != nil {
		seq = *summaryUpTo
	}
	r.mu.Lock()
	cache := r.ensureSummaryEpochLocked()
	prev, _ := cache.Get(threadID)
	changed := prev != seq
	if seq <= 0 {
		cache.Remove(threadID)
	} else {
		cache.Add(threadID, seq)
	}
	r.mu.Unlock()
	if changed {
		r.resetImageOffload(threadID)
		r.resetToolPrune(threadID)
	}
}

func (r *workerCompactionRuntime) recordSummaryEpoch(threadID cloudharness.ThreadID, upToSeq int64) {
	if r == nil || threadID == "" {
		return
	}
	r.mu.Lock()
	cache := r.ensureSummaryEpochLocked()
	if upToSeq <= 0 {
		cache.Remove(threadID)
	} else {
		cache.Add(threadID, upToSeq)
	}
	r.mu.Unlock()
}

func (r *workerCompactionRuntime) summaryEpochLen() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.summaryEpoch == nil {
		return 0
	}
	return r.summaryEpoch.Len()
}

func (r *workerCompactionRuntime) resetImageOffload(threadID cloudharness.ThreadID) {
	if r == nil || r.imageOffload == nil || threadID == "" {
		return
	}
	r.imageOffload.Reset(threadID)
}

func (r *workerCompactionRuntime) resetToolPrune(threadID cloudharness.ThreadID) {
	if r == nil || r.toolPrune == nil || threadID == "" {
		return
	}
	r.toolPrune.Reset(threadID)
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

func (w *Worker) resetToolPrune(threadID cloudharness.ThreadID) {
	if w == nil || w.compaction == nil {
		return
	}
	w.compaction.resetToolPrune(threadID)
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
	w.applyHydratedProjections(threadID, loadedSeqs, state.ImageOffloads, state.ToolPrunes)
	if w.compaction.tokenMeter != nil {
		w.compaction.tokenMeter.HydrateAnchor(threadID, dbToTokenAnchor(state.TokenAnchor))
	}
}

func (w *Worker) hydrateCompactionProjections(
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
	if w.compaction == nil || store == nil || len(loadedSeqs) == 0 {
		return
	}
	state, err := store.GetStepState(ctx, threadID)
	if err != nil {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "load persisted harness compaction projections failed", "thread_id", string(threadID), "error", err)
		}
		return
	}
	w.applyHydratedProjections(threadID, loadedSeqs, state.ImageOffloads, state.ToolPrunes)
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
	w.applyHydratedProjections(threadID, loadedSeqs, persisted, nil)
}

func (w *Worker) applyHydratedProjections(
	threadID cloudharness.ThreadID,
	loadedSeqs []int64,
	imageOffloads []db.HarnessImageOffloadTarget,
	toolPrunes []db.HarnessToolPruneTarget,
) {
	if w == nil || w.compaction == nil || len(loadedSeqs) == 0 {
		return
	}
	hasImages := w.compaction.imageOffload != nil && len(imageOffloads) > 0
	hasPrunes := w.compaction.toolPrune != nil && len(toolPrunes) > 0
	if !hasImages && !hasPrunes {
		if w.compaction.toolPrune != nil {
			w.compaction.toolPrune.Reset(threadID)
		}
		return
	}
	seqToIdx := make(map[int64]int, len(loadedSeqs))
	for idx, seq := range loadedSeqs {
		if seq > 0 {
			seqToIdx[seq] = idx
		}
	}
	if hasImages {
		targets := make([]imageoffload.Target, 0, len(imageOffloads))
		for _, item := range imageOffloads {
			if idx, ok := seqToIdx[item.MessageSeq]; ok && len(item.ImageIndexes) > 0 {
				targets = append(targets, imageoffload.Target{
					MessageIndex: idx,
					ImageIndexes: item.ImageIndexes,
				})
			}
		}
		if len(targets) > 0 {
			w.compaction.imageOffload.ReplaceRecorded(threadID, []imageoffload.Decision{{Targets: targets}})
		}
	}
	if w.compaction.toolPrune != nil {
		if !hasPrunes {
			w.compaction.toolPrune.Reset(threadID)
			return
		}
		targets := make([]pruner.ProjectionTarget, 0, len(toolPrunes))
		for _, item := range toolPrunes {
			if idx, ok := seqToIdx[item.MessageSeq]; ok && item.HeadChars >= 0 && item.TailChars >= 0 {
				targets = append(targets, pruner.ProjectionTarget{
					MessageIndex: idx,
					CallID:       cloudharness.ToolCallID(item.CallID),
					HeadChars:    item.HeadChars,
					TailChars:    item.TailChars,
				})
			}
		}
		w.compaction.toolPrune.ReplaceRecorded(threadID, targets)
	}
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
	threadID := cloudharness.ThreadID(scope.claim.Lease.Ref.EffectiveThreadUUID())
	cachedPrefix := w.resolveCompactionPrefix(threadID, input.Messages)
	summaryPrompt := cloudharness.AssembledPrompt{System: cachedPrefix.system}
	if summaryPrompt.System == "" {
		if assembled, assembleErr := w.assemblePrompt(ctx, threadID, scope.model, true); assembleErr == nil && assembled.System != "" {
			summaryPrompt = assembled
		}
	}
	summaryMessages := compactionbasic.BuildSummarizationMessages(input.Messages)
	if summaryPrompt.System == "" {
		summaryPrompt = cloudharness.AssembledPrompt{System: input.SystemPrompt}
	} else if input.SystemPrompt != "" && input.SystemPrompt != summaryPrompt.System {
		summaryMessages = prependCompactionInstructions(summaryMessages, input.SystemPrompt)
	}
	summaryMessages, err := w.prepareOutboundModelHistory(
		ctx,
		scope.claim.Lease.Ref.WorkspaceUUID,
		scope.claim.Lease.Ref.SessionUUID,
		scope.model,
		summaryPrompt,
		summaryMessages,
	)
	if err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	summaryCfg := scope.model
	summaryCfg.maxOutputTokens = effectiveCompactionMaxOutputTokens(scope.model.maxOutputTokens, int64(input.MaxTokens))

	var client *http.Client
	var call *messages.DirectCall
	var direct *directModelRun
	if run, runErr := w.beginInStepCompactionCall(scope.claim, summaryCfg); runErr == nil && run != nil {
		direct = run
		client = run.client
		call = run.call
		watcher := controlWatcherFromContext(ctx)
		defer func() {
			if !watcher.cancelled() {
				direct.closeIfUnfinished(ctx)
			}
		}()
	} else {
		client, call = w.directModels.NewClient(messages.DirectScope{
			Lease:                   scope.claim.Lease,
			OrganizationUUID:        scope.claim.Lease.Ref.OrganizationUUID,
			WorkspaceUUID:           scope.claim.Lease.Ref.WorkspaceUUID,
			PublicSessionUUID:       scope.claim.Lease.Ref.SessionUUID,
			PublicSessionExternalID: scope.claim.CodeSession.SessionExternalID,
			CodeSessionExternalID:   scope.claim.CodeSession.ExternalID,
			SelectedModel:           summaryCfg.selected,
		})
	}
	callReq := w.buildCallRequest(summaryCfg, summaryPrompt, cachedPrefix.tools, client, "compaction", true)
	callReq.ThreadID = string(threadID)
	callReq.History = summaryMessages
	completed, modelErr := w.effectiveLLMCaller().Complete(ctx, callReq)
	if direct != nil && direct.admissionErr != nil {
		return compactionbasic.SummaryResult{}, direct.admissionFailure(ctx)
	}
	facts, hasFacts := call.Facts()
	if !hasFacts {
		facts = codesessions.HarnessModelFacts{EndedAt: w.now().UTC().Truncate(time.Microsecond), ErrorType: "incomplete_response"}
	}
	w.emitCompactionModelSpan(ctx, scope.claim, scope.session, summaryCfg, "in_step_compaction", facts, completed.Usage, modelErr)
	if modelErr != nil {
		finishErr := w.finishInStepCompactionRun(ctx, direct, facts, "invalid_response")
		if isRequestBodyTooLargeError(modelErr) && countRetainedHistoryImages(input.Messages) > 0 {
			return compactionbasic.SummaryResult{}, &imageoffload.RequiredError{
				Message:       errors.Join(modelErr, finishErr).Error(),
				OffloadImages: 1,
			}
		}
		return compactionbasic.SummaryResult{}, errors.Join(modelErr, finishErr)
	}
	if hasFacts && facts.ErrorType != "" {
		finishErr := w.finishInStepCompactionRun(ctx, direct, facts, "")
		return compactionbasic.SummaryResult{}, errors.Join(fmt.Errorf("compaction summarization reported %s", facts.ErrorType), finishErr)
	}
	if direct != nil && !hasFacts {
		finishErr := w.finishInStepCompactionRun(ctx, direct, facts, "incomplete_response")
		return compactionbasic.SummaryResult{}, errors.Join(errors.New("compaction summarization did not return completion facts"), finishErr)
	}
	if hasFacts {
		completed.Usage = effectiveUsage(facts.Usage, completed.Usage)
	}
	if len(completed.Message.Calls) > 0 {
		finishErr := w.finishInStepCompactionRun(ctx, direct, facts, "invalid_response")
		return compactionbasic.SummaryResult{}, errors.Join(fmt.Errorf("compaction summarization returned unexpected tool calls (%d)", len(completed.Message.Calls)), finishErr)
	}
	summaryText := completed.Message.TextContent("\n")
	if err := compactionbasic.ValidateSummaryText(summaryText); err != nil {
		finishErr := w.finishInStepCompactionRun(ctx, direct, facts, "invalid_response")
		return compactionbasic.SummaryResult{}, errors.Join(err, finishErr)
	}
	if finishErr := w.finishInStepCompactionRun(ctx, direct, facts, ""); finishErr != nil {
		return compactionbasic.SummaryResult{}, finishErr
	}
	return compactionbasic.SummaryResult{
		Summary:   summaryText,
		Provider:  input.Provider,
		Model:     input.Model,
		MaxTokens: int(summaryCfg.maxOutputTokens),
		Usage:     completed.Usage,
	}, nil
}

func (w *Worker) finishInStepCompactionRun(ctx context.Context, direct *directModelRun, facts codesessions.HarnessModelFacts, errType string) error {
	if direct == nil || !direct.opened() {
		return nil
	}
	if facts.EndedAt.IsZero() {
		facts.EndedAt = w.now().UTC().Truncate(time.Microsecond)
	}
	if errType != "" && facts.ErrorType == "" {
		facts.ErrorType = errType
	}
	return direct.finish(ctx, codesessions.HarnessModelFinal{
		Facts: facts,
		Next:  codesessions.HarnessModelCompacted,
	})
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

func prependCompactionInstructions(messages []cloudharness.Message, instructions string) []cloudharness.Message {
	if instructions == "" || len(messages) == 0 {
		return messages
	}
	last, ok := messages[len(messages)-1].(cloudharness.UserMessage)
	if !ok {
		return messages
	}
	out := append([]cloudharness.Message(nil), messages...)
	if last.Text != "" {
		last.Text = instructions + "\n\n" + last.Text
	} else {
		last.Text = instructions
	}
	out[len(out)-1] = last
	return out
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
	scope, ok := stepScopeFromContext(ctx)
	if event.Result == nil {
		if event.Pruned.CharsRemoved > 0 {
			w.persistInStepToolPrunes(ctx, rt, scope, ok, event)
		}
		return
	}
	rt.resetImageOffload(event.ThreadID)
	rt.resetToolPrune(event.ThreadID)
	if rt.tokenMeter != nil {
		rt.tokenMeter.ResetThread(event.ThreadID)
	}
	if !ok {
		return
	}
	w.persistInStepSummary(ctx, rt, scope, event)
}

func (w *Worker) persistInStepToolPrunes(
	ctx context.Context,
	rt *workerCompactionRuntime,
	scope stepScope,
	hasScope bool,
	event compactionbasic.CompactionEvent,
) {
	cfg := pruner.DefaultConfig()
	if rt != nil && rt.pruner != nil {
		cfg = rt.pruner.Config()
	}
	dbTargets, memTargets := buildToolPruneTargets(cfg, scope.loadedSeqs, event.Pruned, 0)
	if rt != nil && rt.toolPrune != nil && len(memTargets) > 0 {
		rt.toolPrune.Record(event.ThreadID, memTargets)
	}
	if !hasScope || len(dbTargets) == 0 {
		return
	}
	pruneStore := resolveToolPruneStore(scope)
	if pruneStore == nil {
		return
	}
	if err := pruneStore.RecordToolPrunes(ctx, event.ThreadID, dbTargets); err != nil {
		if w != nil && w.logger != nil {
			w.logger.WarnContext(ctx, "persist harness tool prune targets failed",
				"thread_id", string(event.ThreadID),
				"error", err,
			)
		}
		return
	}
	w.publishInStepCompactedEvent(ctx, scope.claim, pruneCompactionID(event.ThreadID, dbTargets), event.TokensBefore)
}

func confirmSummarySave(ctx context.Context, store compactionSummaryStore, threadID cloudharness.ThreadID, framed string, upToSeq int64, saveErr error) bool {
	if ctx.Err() != nil || errors.Is(saveErr, db.ErrWorkerEpochMismatch) {
		return false
	}
	if store == nil {
		return false
	}
	latest, err := store.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	return err == nil && latest != nil && latest.UpToOrder == upToSeq && latest.Summary == framed
}

func (w *Worker) persistInStepSummary(
	ctx context.Context,
	rt *workerCompactionRuntime,
	scope stepScope,
	event compactionbasic.CompactionEvent,
) {
	if w == nil || event.OriginalEnd < 0 || event.OriginalEnd >= len(scope.loadedSeqs) {
		return
	}
	publisher, ok := w.turnStarter.(compactionEventPublisher)
	upToSeq := scope.loadedSeqs[event.OriginalEnd]
	if !ok || upToSeq <= 0 {
		return
	}
	framed := compaction.FrameSummary(event.Result.Summary)
	summary := &db.HarnessStepSummary{ThreadID: event.ThreadID, Summary: framed, UpToSeq: upToSeq}
	err := publisher.PublishHarnessCompactedEvent(ctx, scope.claim, event.Result.CompactionID, event.TokensBefore, summary)
	if err != nil && !confirmSummarySave(ctx, scope.summaryStore, event.ThreadID, framed, upToSeq, err) {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "persist harness in-step compaction summary failed", "thread_id", string(event.ThreadID), "up_to_seq", upToSeq, "error", err)
		}
		return
	}
	rt.recordSummaryEpoch(event.ThreadID, upToSeq)
	cfg := pruner.DefaultConfig()
	if rt != nil && rt.pruner != nil {
		cfg = rt.pruner.Config()
	}
	retainedDBTargets, _ := buildToolPruneTargets(cfg, scope.loadedSeqs, event.Pruned, upToSeq)
	w.applyPostSummaryProjections(ctx, scope, event.ThreadID, retainedDBTargets, upToSeq)
	if w.historyCache != nil {
		w.historyCache.EvictThread(string(event.ThreadID))
	}
}

func (w *Worker) applyPostSummaryProjections(
	ctx context.Context,
	scope stepScope,
	threadID cloudharness.ThreadID,
	retainedToolPrunes []db.HarnessToolPruneTarget,
	upToSeq int64,
) {
	if projStore := resolveCompactionProjectionStore(scope); projStore != nil {
		if err := projStore.ApplyCompactionProjections(ctx, threadID, retainedToolPrunes, upToSeq); err != nil && w != nil && w.logger != nil {
			w.logger.WarnContext(ctx, "update harness compaction projections after summary failed",
				"thread_id", string(threadID),
				"up_to_seq", upToSeq,
				"error", err,
			)
		}
		return
	}
	if scope.offloadStore != nil {
		if pruneErr := scope.offloadStore.PruneImageOffloadsUpTo(ctx, threadID, upToSeq); pruneErr != nil && w != nil && w.logger != nil {
			w.logger.WarnContext(ctx, "prune harness image offloads after compaction failed",
				"thread_id", string(threadID),
				"up_to_seq", upToSeq,
				"error", pruneErr,
			)
		}
	}
	if len(retainedToolPrunes) > 0 {
		if pruneStore := resolveToolPruneStore(scope); pruneStore != nil {
			if err := pruneStore.RecordToolPrunes(ctx, threadID, retainedToolPrunes); err != nil && w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, "persist retained harness tool prunes after compaction failed",
					"thread_id", string(threadID),
					"up_to_seq", upToSeq,
					"error", err,
				)
			}
		}
	}
}

func resolveToolPruneStore(scope stepScope) toolPruneStateStore {
	if scope.toolPruneStore != nil {
		return scope.toolPruneStore
	}
	if store, ok := scope.offloadStore.(toolPruneStateStore); ok {
		return store
	}
	return nil
}

func resolveCompactionProjectionStore(scope stepScope) compactionProjectionStore {
	if store, ok := scope.toolPruneStore.(compactionProjectionStore); ok {
		return store
	}
	if store, ok := scope.offloadStore.(compactionProjectionStore); ok {
		return store
	}
	return nil
}

func buildToolPruneTargets(
	cfg pruner.ResolvedConfig,
	loadedSeqs []int64,
	res compaction.PruneResult,
	minSeqExclusive int64,
) ([]db.HarnessToolPruneTarget, []pruner.ProjectionTarget) {
	if len(res.Pruned) == 0 {
		return nil, nil
	}
	memTargets := make([]pruner.ProjectionTarget, 0, len(res.Pruned))
	var dbTargets []db.HarnessToolPruneTarget
	for _, item := range res.Pruned {
		if item.Index < 0 {
			continue
		}
		if minSeqExclusive == 0 {
			memTargets = append(memTargets, pruner.ProjectionTarget{
				MessageIndex: item.Index,
				CallID:       item.CallID,
				HeadChars:    cfg.HeadChars,
				TailChars:    cfg.TailChars,
			})
		}
		if item.Index >= len(loadedSeqs) {
			continue
		}
		seq := loadedSeqs[item.Index]
		if seq <= 0 || seq <= minSeqExclusive {
			continue
		}
		dbTargets = append(dbTargets, db.HarnessToolPruneTarget{
			MessageSeq: seq,
			CallID:     string(item.CallID),
			HeadChars:  cfg.HeadChars,
			TailChars:  cfg.TailChars,
		})
	}
	return dbTargets, memTargets
}

func pruneCompactionID(threadID cloudharness.ThreadID, targets []db.HarnessToolPruneTarget) string {
	var b strings.Builder
	b.Grow(len(threadID) + 8 + len(targets)*8)
	b.WriteString("prune:")
	b.WriteString(string(threadID))
	for _, target := range targets {
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(target.MessageSeq, 10))
	}
	return b.String()
}

func (w *Worker) publishInStepCompactedEvent(ctx context.Context, claim db.HarnessTurnClaim, compactionID string, preCompactionTokens int64) {
	if w == nil || w.turnStarter == nil {
		return
	}
	publisher, ok := w.turnStarter.(compactionEventPublisher)
	if !ok {
		return
	}
	if err := publisher.PublishHarnessCompactedEvent(ctx, claim, compactionID, preCompactionTokens, nil); err != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "publish harness in-step compaction event failed",
			"turn_id", claim.Lease.Ref.UUID,
			"compaction_id", compactionID,
			"error", err,
		)
	}
}
