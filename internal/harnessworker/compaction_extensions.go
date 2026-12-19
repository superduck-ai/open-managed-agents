package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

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
)

type compactionSummaryStore interface {
	LoadLatestCompactionSummaryUpTo(context.Context, cloudharness.ThreadID, *int64) (*cloudharness.CompactionSummary, error)
}

type compactionCommitConfirmer interface {
	ConfirmCompactionCommit(
		ctx context.Context,
		threadID cloudharness.ThreadID,
		compactionID string,
		summary string,
		compactedThroughSeq int64,
		retainedToolPrunes []cloudharness.ToolPruneTarget,
	) (bool, error)
}

type imageOffloadStateStore interface {
	RecordImageOffloads(ctx context.Context, threadID cloudharness.ThreadID, targets []cloudharness.ImageOffloadTarget) error
}

type toolPruneStateStore interface {
	RecordToolPrunes(ctx context.Context, threadID cloudharness.ThreadID, targets []cloudharness.ToolPruneTarget) error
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
) {
	if w == nil || threadID == "" {
		return
	}
	if w.compaction == nil {
		_, _ = w.stepPipeline()
	}
	if w.compaction == nil {
		return
	}
	w.compaction.resetImageOffload(threadID)
	w.compaction.resetToolPrune(threadID)
	if store == nil {
		return
	}
	state, err := store.GetStepState(ctx, threadID)
	if err != nil {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "load persisted harness step state failed", "thread_id", string(threadID), "error", err)
		}
		return
	}
	if w.compaction.tokenMeter != nil {
		w.compaction.tokenMeter.HydrateAnchor(threadID, dbToTokenAnchor(state.TokenAnchor))
	}
}

func (w *Worker) persistImageOffloadDecision(ctx context.Context, threadID cloudharness.ThreadID, decision imageoffload.Decision) {
	scope, ok := stepScopeFromContext(ctx)
	if !ok || scope.offloadStore == nil || len(scope.loadedSeqs) == 0 || len(decision.Targets) == 0 {
		return
	}
	dbTargets := make([]cloudharness.ImageOffloadTarget, 0, len(decision.Targets))
	for _, target := range decision.Targets {
		if target.MessageIndex < 0 || target.MessageIndex >= len(scope.loadedSeqs) {
			continue
		}
		seq := scope.loadedSeqs[target.MessageIndex]
		if seq <= 0 || len(target.ImageIndexes) == 0 {
			continue
		}
		dbTargets = append(dbTargets, cloudharness.ImageOffloadTarget{
			EntrySeq:     seq,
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

func confirmSummarySave(ctx context.Context, store compactionSummaryStore, threadID cloudharness.ThreadID, summary *db.HarnessStepSummary, saveErr error) bool {
	if ctx.Err() != nil || errors.Is(saveErr, db.ErrWorkerEpochMismatch) || errors.Is(saveErr, db.ErrInvalidState) {
		return false
	}
	if store == nil || summary == nil {
		return false
	}
	if summary.CompactionID != "" {
		if confirmer, ok := store.(compactionCommitConfirmer); ok {
			confirmed, err := confirmer.ConfirmCompactionCommit(ctx, threadID, summary.CompactionID, summary.Summary, summary.UpToSeq, summary.RetainedToolPrunes)
			return err == nil && confirmed
		}
	}
	latest, err := store.LoadLatestCompactionSummaryUpTo(ctx, threadID, nil)
	return err == nil && latest != nil && latest.UpToOrder == summary.UpToSeq && latest.Summary == summary.Summary
}

func (w *Worker) persistInStepSummary(
	ctx context.Context,
	rt *workerCompactionRuntime,
	scope stepScope,
	event compactionbasic.CompactionEvent,
) bool {
	if w == nil || event.OriginalEnd < 0 || event.OriginalEnd >= len(scope.loadedSeqs) {
		return false
	}
	publisher, ok := w.turnStarter.(compactionEventPublisher)
	upToSeq := scope.loadedSeqs[event.OriginalEnd]
	if !ok || upToSeq <= 0 {
		return false
	}
	cfg := pruner.DefaultConfig()
	if rt != nil && rt.pruner != nil {
		cfg = rt.pruner.Config()
	}
	retainedDBTargets, _ := buildToolPruneTargets(cfg, scope.loadedSeqs, event.Pruned, upToSeq)
	framed := compaction.FrameSummary(event.Result.Summary)
	summary := &db.HarnessStepSummary{
		ThreadID:           event.ThreadID,
		CompactionID:       event.Result.CompactionID,
		Summary:            framed,
		UpToSeq:            upToSeq,
		RetainedToolPrunes: retainedDBTargets,
	}
	err := publisher.PublishHarnessCompactedEvent(ctx, scope.claim, event.Result.CompactionID, event.TokensBefore, summary)
	if err != nil && !confirmSummarySave(ctx, scope.summaryStore, event.ThreadID, summary, err) {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "persist harness in-step compaction summary failed", "thread_id", string(event.ThreadID), "up_to_seq", upToSeq, "error", err)
		}
		return false
	}
	if w.historyCache != nil {
		w.historyCache.EvictThread(string(event.ThreadID))
	}
	return true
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

func buildToolPruneTargets(
	cfg pruner.ResolvedConfig,
	loadedSeqs []int64,
	res compaction.PruneResult,
	minSeqExclusive int64,
) ([]cloudharness.ToolPruneTarget, []pruner.ProjectionTarget) {
	if len(res.Pruned) == 0 {
		return nil, nil
	}
	memTargets := make([]pruner.ProjectionTarget, 0, len(res.Pruned))
	var dbTargets []cloudharness.ToolPruneTarget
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
		dbTargets = append(dbTargets, cloudharness.ToolPruneTarget{
			EntrySeq:      seq,
			CallID:        string(item.CallID),
			HeadChars:     cfg.HeadChars,
			TailChars:     cfg.TailChars,
			Marker:        pruner.Marker,
			PrunerVersion: cloudharness.CurrentToolPruneVersion,
		})
	}
	return dbTargets, memTargets
}

func pruneCompactionID(threadID cloudharness.ThreadID, targets []cloudharness.ToolPruneTarget) string {
	var b strings.Builder
	b.Grow(len(threadID) + 8 + len(targets)*8)
	b.WriteString("prune:")
	b.WriteString(string(threadID))
	for _, target := range targets {
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(target.EntrySeq, 10))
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
