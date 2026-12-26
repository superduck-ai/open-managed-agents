package harnessworker

import (
	"context"
	"errors"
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

func (w *Worker) newCompactionRuntime(exec *stepExecution) (*workerCompactionRuntime, error) {
	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(context.Context, tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: imageRequestPricingForModel(exec.params.model)}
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
			w.persistImageOffloadDecision(ctx, exec, threadID, decision)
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
	var cooldown compactionbasic.PressureCooldown
	if w != nil && w.pressureFailures != nil {
		cooldown = w.pressureFailures.check
	}
	basicEngine, err := compactionbasic.NewEngine(compactionbasic.Options{
		PressureCooldown: cooldown,
		Priority:         compactionBasicPriority,
		PreStepPriority:  compactionBasicPreStepPriority,
		Config:           cfg,
		Pruner:           toolPruner,
		SummaryRecoverer: imgEngine.RecoverSummaryError,
		Summarizer: compactionbasic.SummarizerFunc(func(ctx context.Context, input compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
			return w.summarizeCompactionRegion(ctx, exec, input)
		}),
		Meter:                meterAdapter,
		PostModelAutoCompact: false,
		OnWarn: func(ctx context.Context, targetKey, msg string, warnErr error) {
			if w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, msg, "target", targetKey, "error", warnErr)
			}
		},
		OnCompacted: func(ctx context.Context, event compactionbasic.CompactionEvent) bool {
			return w.handleInStepCompacted(ctx, exec, event)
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

func (s *stepExecution) resetImageOffload(threadID cloudharness.ThreadID) {
	if s == nil || s.compaction == nil {
		return
	}
	s.compaction.resetImageOffload(threadID)
}

func (s *stepExecution) resetToolPrune(threadID cloudharness.ThreadID) {
	if s == nil || s.compaction == nil {
		return
	}
	s.compaction.resetToolPrune(threadID)
}

func (s *stepExecution) hydrateTokenAnchor(ctx context.Context, threadID cloudharness.ThreadID) {
	if s == nil || s.compaction == nil || threadID == "" {
		return
	}
	if s.params.claim.Watermark.Exists && string(threadID) == s.params.claim.Lease.Ref.EffectiveThreadUUID() {
		if s.compaction.tokenMeter != nil {
			s.compaction.tokenMeter.HydrateAnchor(threadID, dbToTokenAnchor(s.params.claim.Watermark.TokenAnchor))
		}
		return
	}
	if s.params.stepStateStore == nil {
		return
	}
	state, err := s.params.stepStateStore.GetStepState(ctx, threadID)
	if err != nil {
		if s.worker != nil && s.worker.logger != nil {
			s.worker.logger.WarnContext(ctx, "load persisted harness step state failed", "thread_id", string(threadID), "error", err)
		}
		return
	}
	if s.compaction.tokenMeter != nil {
		s.compaction.tokenMeter.HydrateAnchor(threadID, dbToTokenAnchor(state.TokenAnchor))
	}
}

func (w *Worker) persistImageOffloadDecision(ctx context.Context, exec *stepExecution, threadID cloudharness.ThreadID, decision imageoffload.Decision) {
	if exec == nil || exec.params.offloadStore == nil || len(exec.historySeqs.seqs) == 0 || len(decision.Targets) == 0 {
		return
	}
	dbTargets := make([]cloudharness.ImageOffloadTarget, 0, len(decision.Targets))
	for _, target := range decision.Targets {
		seq, ok := exec.historySeqs.seqAt(target.MessageIndex)
		if !ok || len(target.ImageIndexes) == 0 {
			continue
		}
		dbTargets = append(dbTargets, cloudharness.ImageOffloadTarget{
			MessageID:    exec.historySeqs.messageID(target.MessageIndex),
			EntrySeq:     seq,
			ImageIndexes: target.ImageIndexes,
		})
	}
	if len(dbTargets) == 0 {
		return
	}
	if err := exec.params.offloadStore.RecordImageOffloads(ctx, threadID, dbTargets); err != nil && w != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "persist harness image offload decision failed", "thread_id", string(threadID), "error", err)
	}
}

func (s *stepExecution) currentTokenAnchor(threadID cloudharness.ThreadID) *db.HarnessTokenAnchor {
	if s == nil || s.compaction == nil || s.compaction.tokenMeter == nil || threadID == "" {
		return nil
	}
	anchor, ok := s.compaction.tokenMeter.Anchor(threadID)
	if !ok {
		return nil
	}
	return tokenAnchorToDB(anchor)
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

func (w *Worker) summarizeCompactionRegion(ctx context.Context, exec *stepExecution, input compactionbasic.SummarizationInput) (compactionbasic.SummaryResult, error) {
	if exec == nil || w == nil || w.directModels == nil {
		return compactionbasic.SummaryResult{}, compactionbasic.ErrNoSummaryModel
	}
	params := exec.params
	threadID := cloudharness.ThreadID(params.claim.Lease.Ref.EffectiveThreadUUID())
	cachedPrefix := w.resolveCompactionPrefix(threadID, input.Messages)
	summaryPrompt := cloudharness.AssembledPrompt{System: cachedPrefix.system}
	if summaryPrompt.System == "" && exec.pipeline != nil {
		if assembled, assembleErr := exec.assemblePrompt(ctx, threadID, true); assembleErr == nil && assembled.System != "" {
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
		params.claim.Lease.Ref.WorkspaceUUID,
		params.claim.Lease.Ref.SessionUUID,
		params.model,
		summaryPrompt,
		summaryMessages,
	)
	if err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	summaryCfg := params.model
	summaryCfg.maxOutputTokens = effectiveCompactionMaxOutputTokens(params.model.maxOutputTokens, int64(input.MaxTokens))

	var client *http.Client
	var call *messages.DirectCall
	var direct *directModelRun
	if run, runErr := w.beginInStepCompactionCall(params.claim, summaryCfg); runErr == nil && run != nil {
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
			Lease:                   params.claim.Lease,
			OrganizationUUID:        params.claim.Lease.Ref.OrganizationUUID,
			WorkspaceUUID:           params.claim.Lease.Ref.WorkspaceUUID,
			PublicSessionUUID:       params.claim.Lease.Ref.SessionUUID,
			PublicSessionExternalID: params.claim.CodeSession.SessionExternalID,
			CodeSessionExternalID:   params.claim.CodeSession.ExternalID,
			SelectedModel:           summaryCfg.selected,
		})
	}
	res, err := w.executeCompactionModelCall(ctx, compactionModelCall{
		claim:              params.claim,
		session:            params.session,
		config:             summaryCfg,
		prompt:             summaryPrompt,
		tools:              cachedPrefix.tools,
		history:            summaryMessages,
		purpose:            "in_step_compaction",
		client:             client,
		call:               call,
		direct:             direct,
		imageOffloadSource: input.Messages,
		propagateDeferred:  false,
		finishOnError: func(finishCtx context.Context, facts codesessions.HarnessModelFacts, defaultErrType string) error {
			return w.finishInStepCompactionRun(finishCtx, direct, facts, defaultErrType)
		},
	})
	if err != nil {
		return compactionbasic.SummaryResult{}, err
	}
	if finishErr := w.finishInStepCompactionRun(ctx, direct, res.facts, ""); finishErr != nil {
		return compactionbasic.SummaryResult{}, finishErr
	}
	return compactionbasic.SummaryResult{
		Summary:   res.summary,
		RawOutput: res.output,
		Provider:  input.Provider,
		Model:     input.Model,
		MaxTokens: int(summaryCfg.maxOutputTokens),
		Usage:     res.usage,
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

func (w *Worker) handleInStepCompacted(ctx context.Context, exec *stepExecution, event compactionbasic.CompactionEvent) bool {
	if w != nil && w.logger != nil {
		shadowedCount := 0
		if event.Result != nil {
			shadowedCount = event.Result.ShadowedCount
		}
		w.logger.InfoContext(ctx, "harness in-step compaction proposed",
			"trigger", string(event.Trigger),
			"thread_id", string(event.ThreadID),
			"pruned_chars", event.Pruned.CharsRemoved,
			"shadowed_count", shadowedCount,
			"tokens_before", event.TokensBefore,
		)
	}
	if event.Result == nil {
		if event.Pruned.CharsRemoved > 0 {
			w.persistInStepToolPrunes(ctx, exec, event)
		}
		return true
	}
	if exec == nil || !w.persistInStepSummary(ctx, exec, event) {
		return false
	}
	exec.historySeqs.advanceCompaction(event.OriginalEnd, event.Result.CompactionID)
	exec.compactedInStep = true
	exec.resetImageOffload(event.ThreadID)
	exec.resetToolPrune(event.ThreadID)
	if exec.compaction != nil && exec.compaction.tokenMeter != nil {
		exec.compaction.tokenMeter.ResetThread(event.ThreadID)
	}
	return true
}

func (w *Worker) persistInStepToolPrunes(
	ctx context.Context,
	exec *stepExecution,
	event compactionbasic.CompactionEvent,
) {
	if exec == nil {
		return
	}
	cfg := pruner.DefaultConfig()
	if exec.compaction != nil && exec.compaction.pruner != nil {
		cfg = exec.compaction.pruner.Config()
	}
	dbTargets, memTargets := buildToolPruneTargets(cfg, exec.historySeqs, event.Pruned, 0)
	if exec.compaction != nil && exec.compaction.toolPrune != nil && len(memTargets) > 0 {
		exec.compaction.toolPrune.Record(event.ThreadID, memTargets)
	}
	if len(dbTargets) == 0 {
		return
	}
	pruneStore := resolveToolPruneStore(exec.params)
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
	w.publishInStepCompactedEvent(ctx, exec.params.claim, pruneCompactionID(event.ThreadID, dbTargets), event.TokensBefore)
}

func confirmSummarySave(ctx context.Context, store compactionCommitConfirmer, threadID cloudharness.ThreadID, summary *db.HarnessStepSummary, saveErr error) bool {
	if ctx.Err() != nil || errors.Is(saveErr, db.ErrWorkerEpochMismatch) || errors.Is(saveErr, db.ErrInvalidState) {
		return false
	}
	if store == nil || summary == nil || summary.CompactionID == "" || summary.ThreadID != threadID {
		return false
	}
	confirmed, err := store.ConfirmCompactionCommit(ctx, threadID, summary.CompactionID, summary.Summary, summary.UpToSeq, summary.RetainedToolPrunes)
	return err == nil && confirmed
}

func (w *Worker) persistInStepSummary(
	ctx context.Context,
	exec *stepExecution,
	event compactionbasic.CompactionEvent,
) bool {
	if w == nil || exec == nil || event.Result == nil || event.Result.CompactionID == "" || event.Result.Summary == "" || event.OriginalStart != 0 {
		return false
	}
	upToSeq, ok := exec.historySeqs.seqAt(event.OriginalEnd)
	if !ok {
		return false
	}
	publisher, ok := w.turnStarter.(compactionEventPublisher)
	if !ok {
		return false
	}
	cfg := pruner.DefaultConfig()
	if exec.compaction != nil && exec.compaction.pruner != nil {
		cfg = exec.compaction.pruner.Config()
	}
	retainedDBTargets, _ := buildToolPruneTargets(cfg, exec.historySeqs, event.Pruned, upToSeq)
	framed := compaction.FrameSummary(event.Result.Summary)
	summary := &db.HarnessStepSummary{
		Facts:              db.HarnessSummaryFacts{Text: event.Result.Summary, Turn: new(int64(exec.params.claim.TurnNumber)), Model: cloudharness.NewSummaryModel(event.Result.Provider, event.Result.Model, int64(event.Result.MaxTokens), event.Result.Usage, event.Result.RawOutput)},
		ThreadID:           event.ThreadID,
		CompactionID:       event.Result.CompactionID,
		Summary:            framed,
		UpToSeq:            upToSeq,
		RetainedToolPrunes: retainedDBTargets,
	}
	err := publisher.PublishHarnessCompactedEvent(ctx, exec.params.claim, event.Result.CompactionID, event.TokensBefore, summary)
	if err != nil && !confirmSummarySave(ctx, exec.params.summaryStore, event.ThreadID, summary, err) {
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

func resolveToolPruneStore(params stepParams) toolPruneStateStore {
	if params.toolPruneStore != nil {
		return params.toolPruneStore
	}
	if store, ok := params.offloadStore.(toolPruneStateStore); ok {
		return store
	}
	return nil
}

func buildToolPruneTargets(
	cfg pruner.ResolvedConfig,
	history stepHistorySeqs,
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
		seq, ok := history.seqAt(item.Index)
		if !ok || seq <= minSeqExclusive {
			continue
		}
		dbTargets = append(dbTargets, cloudharness.ToolPruneTarget{
			MessageID:     history.messageID(item.Index),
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
