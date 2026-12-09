package basic

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

const (
	ExtensionName             = "compaction-basic"
	ContextWindowExceededCode = "CONTEXT_WINDOW_EXCEEDED"
	defaultPriority           = 200
)

type ContextWindowExceededError struct {
	Message string
}

func (e *ContextWindowExceededError) Error() string {
	if e == nil || e.Message == "" {
		return "request too large for model context"
	}
	return e.Message
}

func (e *ContextWindowExceededError) ErrorCode() string {
	return ContextWindowExceededCode
}

type ModelContextInfo struct {
	ContextWindow    int
	DefaultMaxTokens int
}

type CompactRequest struct {
	ThreadID                 harness.ThreadID
	Target                   ModelTarget
	APIBackend               string
	Effort                   string
	ContextWindow            int
	ReservedCompletionTokens int
	Tools                    []harness.ToolSchema
	Prompt                   harness.AssembledPrompt
	History                  []harness.Message
	LastAnsweredTarget       *ModelTarget
}

type CompactionEvent struct {
	Trigger       compaction.CompactionTrigger
	ThreadID      harness.ThreadID
	Target        ModelTarget
	Result        *compaction.CompactionResult
	Pruned        compaction.PruneResult
	OriginalStart int
	OriginalEnd   int
	TokensBefore  int64
}

type Options struct {
	Name                 string
	Priority             int
	PreStepPriority      int
	Config               Config
	Summarizer           Summarizer
	Pruner               compaction.HistoryPruner
	SummaryRecoverer     compaction.SummaryErrorRecoverer
	Meter                compaction.TokenMeter
	ResolveModelInfo     func(ctx context.Context, target ModelTarget) (ModelContextInfo, error)
	IsContextOverflow    func(err error, errorType string) bool
	OnWarn               func(ctx context.Context, targetKey string, msg string, err error)
	OnCompacted          func(ctx context.Context, event CompactionEvent)
	PostModelAutoCompact bool
}

type Engine struct {
	name                 string
	priority             int
	preStepPriority      int
	config               ResolvedConfig
	summarizer           Summarizer
	pruner               compaction.HistoryPruner
	recover              compaction.SummaryErrorRecoverer
	meter                compaction.TokenMeter
	resolveModelInfo     func(ctx context.Context, target ModelTarget) (ModelContextInfo, error)
	isContextOverflow    func(err error, errorType string) bool
	onWarn               func(ctx context.Context, targetKey string, msg string, err error)
	onCompacted          func(ctx context.Context, event CompactionEvent)
	postModelAutoCompact bool

	mu              sync.Mutex
	overflowRetries map[harness.ThreadID]int
	warnedTargets   map[string]struct{}
	answeredTargets map[harness.ThreadID]ModelTarget
	activeThreads   map[harness.ThreadID]struct{}
}

func NewEngine(opts Options) (*Engine, error) {
	resolved, err := ResolveConfig(opts.Config)
	if err != nil {
		return nil, err
	}
	name := opts.Name
	if name == "" {
		name = ExtensionName
	}
	priority := opts.Priority
	if priority == 0 {
		priority = defaultPriority
	}
	preStepPriority := opts.PreStepPriority
	if preStepPriority == 0 {
		preStepPriority = priority
	}
	meter := opts.Meter
	if meter == nil {
		meter = compaction.DefaultTokenMeter{}
	}
	isOverflow := opts.IsContextOverflow
	if isOverflow == nil {
		isOverflow = DefaultIsContextOverflow
	}
	return &Engine{
		name:                 name,
		priority:             priority,
		preStepPriority:      preStepPriority,
		config:               resolved,
		summarizer:           opts.Summarizer,
		pruner:               opts.Pruner,
		recover:              opts.SummaryRecoverer,
		meter:                meter,
		resolveModelInfo:     opts.ResolveModelInfo,
		isContextOverflow:    isOverflow,
		onWarn:               opts.OnWarn,
		onCompacted:          opts.OnCompacted,
		postModelAutoCompact: opts.PostModelAutoCompact,
		overflowRetries:      make(map[harness.ThreadID]int),
		warnedTargets:        make(map[string]struct{}),
		answeredTargets:      make(map[harness.ThreadID]ModelTarget),
		activeThreads:        make(map[harness.ThreadID]struct{}),
	}, nil
}

var (
	structuredContextOverflowPattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])context[\s_-](?:length|window)[\s_-](?:exceed(?:ed|s)?|overflow(?:ed)?|limit[\s_-]exceeded)(?:$|[^a-z0-9])`)
	maxContextLengthPattern          = regexp.MustCompile(`(?i)\b(?:maximum|max)(?:\s+(?:allowed|supported))?\s+context\s+(?:length|window)\b`)
	tooLargeForContextPattern        = regexp.MustCompile(`(?i)\b(?:request|prompt|input|messages?)\s+(?:is\s+|are\s+)?too\s+(?:large|long)\s+for\s+(?:(?:this|the)\s+)?(?:model(?:'s)?\s+)?context(?:\s+window)?\b`)
	tooLargeForModelPattern          = regexp.MustCompile(`(?i)\b(?:input|prompt|request)\s+(?:is\s+)?too\s+(?:long|large)\s+for\s+(?:this|the)\s+model\b`)
	exceedsModelContextPattern       = regexp.MustCompile(`(?i)\b(?:input|prompt|request|messages?)\b.{0,40}\b(?:exceed(?:s|ed)?|overflows?|is\s+larger\s+than)\b.{0,40}\b(?:the\s+)?(?:model(?:'s)?\s+)?context(?:\s+(?:length|window))?\b`)
	inputRangeOverflowPattern        = regexp.MustCompile(`InternalError\.Algo\.InvalidParameter:\s*Range of input length should be \[1,\s*[1-9]\d*\]`)
)

func DefaultIsContextOverflow(err error, errorType string) bool {
	if errorType == ContextWindowExceededCode || strings.EqualFold(errorType, "context_window_exceeded") {
		return true
	}
	var overflowErr *ContextWindowExceededError
	if errors.As(err, &overflowErr) {
		return true
	}
	if err == nil {
		return false
	}
	detail := err.Error()
	lower := strings.ToLower(detail)
	if strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "context window exceeded") ||
		strings.Contains(lower, "maximum context length") {
		return true
	}
	return structuredContextOverflowPattern.MatchString(detail) ||
		maxContextLengthPattern.MatchString(detail) ||
		tooLargeForContextPattern.MatchString(detail) ||
		tooLargeForModelPattern.MatchString(detail) ||
		exceedsModelContextPattern.MatchString(detail) ||
		inputRangeOverflowPattern.MatchString(detail)
}

func (e *Engine) Name() string {
	return e.name
}

func (e *Engine) Config() ResolvedConfig {
	return e.config
}

func (e *Engine) Register(b *harness.ExtensionBuilder) error {
	if e.config.Auto {
		b.UsePreStep(e.name, e.preStepPriority, e.preStepMiddleware)
		b.UseModelError(e.name, e.priority, e.modelErrorMiddleware)
		b.UsePostModel(e.name, e.priority, e.postModelMiddleware)
	} else if e.postModelAutoCompact {
		b.UsePostModel(e.name, e.priority, e.postModelMiddleware)
	}
	return nil
}

func (e *Engine) preStepMiddleware(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	if ctx.Err() != nil {
		return next(ctx, req)
	}
	target := ModelTarget{Provider: req.Provider, Model: req.ModelID}
	if target.Model != "" || req.ContextWindow > 0 {
		_, updatedHistory, err := e.CompactIfNeeded(ctx, CompactRequest{
			ThreadID:                 req.ThreadID,
			Target:                   target,
			APIBackend:               req.APIBackend,
			Effort:                   req.Effort,
			ContextWindow:            int(req.ContextWindow),
			ReservedCompletionTokens: int(req.ReservedCompletionTokens),
			Tools:                    req.Tools,
			Prompt:                   req.Prompt,
			History:                  req.History,
		}, compaction.TriggerPressure)
		if updatedHistory != nil {
			req.History = updatedHistory
		}
		if err != nil {
			e.warnPressureFailure(ctx, err)
		}
	}
	return next(ctx, req)
}

func (e *Engine) modelErrorMiddleware(ctx context.Context, req harness.ModelErrorRequest, next harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
	if ctx.Err() != nil || req.Streamed || !e.isContextOverflow(req.Error, req.ErrorType) {
		return next(ctx, req)
	}
	target := ModelTarget{Provider: req.Provider, Model: req.ModelID}
	if target.Provider == "" && target.Model == "" && req.ContextWindow <= 0 {
		return next(ctx, req)
	}
	policy := ResolveTargetPolicy(e.config, target)
	retries := e.OverflowRetries(req.ThreadID)
	if retries >= policy.MaxOverflowRetries {
		return next(ctx, req)
	}
	_, updatedHistory, progressed, err := e.runOverflowRecovery(ctx, CompactRequest{
		ThreadID:                 req.ThreadID,
		Target:                   target,
		APIBackend:               req.APIBackend,
		Effort:                   req.Effort,
		ContextWindow:            int(req.ContextWindow),
		ReservedCompletionTokens: int(req.ReservedCompletionTokens),
		Tools:                    req.Tools,
		Prompt:                   req.Prompt,
		History:                  req.History,
	})
	if ctx.Err() != nil {
		return next(ctx, req)
	}
	if err != nil {
		if progressed {
			e.warn(ctx, target.Key(), "context-overflow compaction failed after durable prune; retrying", err)
			e.incrementOverflowRetries(req.ThreadID)
			return harness.ModelErrorDecision{
				Action:  harness.ModelErrorRetry,
				History: updatedHistory,
				Prompt:  req.Prompt,
			}, nil
		}
		e.warn(ctx, target.Key(), "context-overflow compaction failed; preserving original request error", err)
		return next(ctx, req)
	}
	if !progressed {
		return next(ctx, req)
	}
	e.incrementOverflowRetries(req.ThreadID)
	return harness.ModelErrorDecision{
		Action:  harness.ModelErrorRetry,
		History: updatedHistory,
		Prompt:  req.Prompt,
	}, nil
}

func (e *Engine) postModelMiddleware(ctx context.Context, req harness.PostModelRequest, next harness.PostModelNext) (harness.PostModelDecision, error) {
	e.ResetOverflowRetries(req.ThreadID)
	decision, err := next(ctx, req)
	if err != nil {
		return decision, err
	}
	if e.postModelAutoCompact && !decision.RequestCompaction {
		usedTokens := harness.StepContextTokens(req.Usage, req.EstimatedInput, req.EstimatedOutput)
		if harness.ShouldAutoCompact(req.ContextWindow, usedTokens) {
			decision.RequestCompaction = true
			decision.PreCompactionTokens = usedTokens
		}
	}
	return decision, nil
}

func (e *Engine) RecordAnsweredTarget(threadID harness.ThreadID, target ModelTarget) {
	if threadID == "" || (target.Provider == "" && target.Model == "") {
		return
	}
	e.mu.Lock()
	e.answeredTargets[threadID] = target
	e.mu.Unlock()
}

func (e *Engine) OverflowRetries(threadID harness.ThreadID) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.overflowRetries[threadID]
}

func (e *Engine) ResetOverflowRetries(threadID harness.ThreadID) {
	e.mu.Lock()
	delete(e.overflowRetries, threadID)
	e.mu.Unlock()
}

func (e *Engine) incrementOverflowRetries(threadID harness.ThreadID) {
	e.mu.Lock()
	e.overflowRetries[threadID]++
	e.mu.Unlock()
}

func (e *Engine) CompactIfNeeded(ctx context.Context, req CompactRequest, trigger compaction.CompactionTrigger) (*compaction.CompactionResult, []harness.Message, error) {
	if req.Target.Provider == "" && req.Target.Model == "" && req.ContextWindow <= 0 {
		return nil, nil, nil
	}
	switch trigger {
	case compaction.TriggerPressure:
		return e.compactPressure(ctx, req, false)
	case compaction.TriggerContextOverflow:
		return e.compactOverflow(ctx, req)
	default:
		return nil, nil, fmt.Errorf("unsupported compaction trigger %q", trigger)
	}
}

func (e *Engine) CompactForModelSwitch(ctx context.Context, req CompactRequest) (*compaction.CompactionResult, []harness.Message, error) {
	return e.compactPressure(ctx, req, true)
}

func (e *Engine) CompactRegion(ctx context.Context, req CompactRequest, start, end int) (*compaction.CompactionResult, error) {
	if err := e.acquireThread(req.ThreadID); err != nil {
		return nil, err
	}
	defer e.releaseThread(req.ThreadID)
	policy := ResolveTargetPolicy(e.config, req.Target)
	summaryTarget := e.resolveSummaryTarget(req, policy)
	return compactHistoryRegion(ctx, regionCompactParams{
		threadID:                 req.ThreadID,
		target:                   req.Target,
		apiBackend:               req.APIBackend,
		effort:                   req.Effort,
		reservedCompletionTokens: req.ReservedCompletionTokens,
		tools:                    req.Tools,
		prompt:                   req.Prompt,
		history:                  req.History,
		start:                    start,
		end:                      end,
		summaryTarget:            summaryTarget,
		maxTokens:                policy.MaxTokens,
		meter:                    e.meter,
		summarizer:               e.summarizer,
		recover:                  e.recover,
	})
}

func (e *Engine) CompactNow(ctx context.Context, req CompactRequest, sourceCommandID string) (*compaction.CompactionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := e.acquireThread(req.ThreadID); err != nil {
		return nil, err
	}
	defer e.releaseThread(req.ThreadID)
	measurement, err := e.measureHistory(ctx, req, req.History)
	if err != nil {
		return nil, err
	}
	rng, err := SelectCompactableRange(req.History, measurement, 0)
	if err != nil || rng == nil {
		return nil, err
	}
	policy := ResolveTargetPolicy(e.config, req.Target)
	summaryTarget := e.resolveSummaryTarget(req, policy)
	return compactHistoryRegion(ctx, regionCompactParams{
		threadID:                 req.ThreadID,
		target:                   req.Target,
		apiBackend:               req.APIBackend,
		effort:                   req.Effort,
		reservedCompletionTokens: req.ReservedCompletionTokens,
		tools:                    req.Tools,
		prompt:                   req.Prompt,
		history:                  req.History,
		start:                    rng.Start,
		end:                      rng.End,
		summaryTarget:            summaryTarget,
		maxTokens:                policy.MaxTokens,
		sourceCommandID:          sourceCommandID,
		meter:                    e.meter,
		summarizer:               e.summarizer,
		recover:                  e.recover,
	})
}

func (e *Engine) compactPressure(ctx context.Context, req CompactRequest, requireBelowThreshold bool) (*compaction.CompactionResult, []harness.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	policy := ResolveTargetPolicy(e.config, req.Target)
	contextWindow, reserved, err := e.resolveCapacity(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	spec, err := ResolveCompactSpec(policy, contextWindow, reserved)
	if err != nil {
		return nil, nil, err
	}
	history := compaction.CloneHistory(req.History)
	measurement, err := e.measureHistory(ctx, req, history)
	if err != nil {
		return nil, nil, err
	}
	tokensBefore := measurement.TotalTokens
	if measurement.TotalTokens < int64(spec.ThresholdTokens) {
		return nil, nil, nil
	}
	pruned := false
	var pruneRes compaction.PruneResult
	if e.pruner != nil {
		nextHistory, res := e.pruner.PruneHistory(history)
		if res.CharsRemoved > 0 {
			history = nextHistory
			pruneRes = res
			pruned = true
			measurement, err = e.measureHistory(ctx, req, history)
			if err != nil {
				e.notifyPressureProgress(ctx, req, nil, pruneRes, -1, tokensBefore)
				return nil, history, err
			}
		}
	}
	if measurement.TotalTokens < int64(spec.ThresholdTokens) {
		if pruned {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:      compaction.TriggerPressure,
				ThreadID:     req.ThreadID,
				Target:       req.Target,
				Pruned:       pruneRes,
				TokensBefore: tokensBefore,
			})
			return nil, history, nil
		}
		return nil, nil, nil
	}
	var lastResult *compaction.CompactionResult
	originalEnd := -1
	for attempt := 0; attempt <= spec.CompactionRetries; attempt++ {
		rng, rangeErr := SelectCompactableRange(history, measurement, int64(spec.RetainTokens))
		if rangeErr != nil {
			e.notifyPressureProgress(ctx, req, lastResult, pruneRes, originalEnd, tokensBefore)
			return lastResult, history, rangeErr
		}
		if rng == nil {
			if lastResult == nil && !requireBelowThreshold {
				if pruned {
					e.notifyCompacted(ctx, CompactionEvent{
						Trigger:      compaction.TriggerPressure,
						ThreadID:     req.ThreadID,
						Target:       req.Target,
						Pruned:       pruneRes,
						TokensBefore: tokensBefore,
					})
					return nil, history, nil
				}
				return nil, nil, nil
			}
			e.notifyPressureProgress(ctx, req, lastResult, pruneRes, originalEnd, tokensBefore)
			return lastResult, history, fmt.Errorf(
				"no safe compaction range can reduce context below threshold (%d estimated tokens >= threshold %d)",
				measurement.TotalTokens, spec.ThresholdTokens,
			)
		}
		attemptReq := req
		attemptReq.History = history
		res, compactErr := e.CompactRegion(ctx, attemptReq, rng.Start, rng.End)
		if compactErr != nil {
			e.notifyPressureProgress(ctx, req, lastResult, pruneRes, originalEnd, tokensBefore)
			return lastResult, history, compactErr
		}
		if originalEnd < 0 {
			originalEnd = res.End
		} else {
			originalEnd += res.End
		}
		lastResult = res
		history = res.History
		measurement, err = e.measureHistory(ctx, req, history)
		if err != nil {
			e.notifyPressureProgress(ctx, req, lastResult, pruneRes, originalEnd, tokensBefore)
			return lastResult, history, err
		}
		if measurement.TotalTokens < int64(spec.ThresholdTokens) {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:       compaction.TriggerPressure,
				ThreadID:      req.ThreadID,
				Target:        req.Target,
				Result:        lastResult,
				Pruned:        pruneRes,
				OriginalStart: 0,
				OriginalEnd:   originalEnd,
				TokensBefore:  tokensBefore,
			})
			return lastResult, history, nil
		}
	}
	e.notifyPressureProgress(ctx, req, lastResult, pruneRes, originalEnd, tokensBefore)
	return lastResult, history, fmt.Errorf(
		"compaction still above threshold after %d compaction attempts (%d estimated tokens >= threshold %d)",
		spec.CompactionRetries+1, measurement.TotalTokens, spec.ThresholdTokens,
	)
}

func (e *Engine) notifyPressureProgress(
	ctx context.Context,
	req CompactRequest,
	result *compaction.CompactionResult,
	pruned compaction.PruneResult,
	originalEnd int,
	tokensBefore int64,
) {
	if result == nil && pruned.CharsRemoved == 0 {
		return
	}
	e.notifyCompacted(ctx, CompactionEvent{
		Trigger:       compaction.TriggerPressure,
		ThreadID:      req.ThreadID,
		Target:        req.Target,
		Result:        result,
		Pruned:        pruned,
		OriginalStart: 0,
		OriginalEnd:   originalEnd,
		TokensBefore:  tokensBefore,
	})
}

func (e *Engine) compactOverflow(ctx context.Context, req CompactRequest) (*compaction.CompactionResult, []harness.Message, error) {
	res, history, progressed, err := e.runOverflowRecovery(ctx, req)
	if err != nil {
		return nil, history, err
	}
	if !progressed {
		return nil, nil, nil
	}
	return res, history, nil
}

func (e *Engine) runOverflowRecovery(ctx context.Context, req CompactRequest) (*compaction.CompactionResult, []harness.Message, bool, error) {
	history := compaction.CloneHistory(req.History)
	initialMeasurement, err := e.measureHistory(ctx, req, history)
	if err != nil {
		return nil, history, false, err
	}
	tokensBefore := initialMeasurement.TotalTokens
	pruned := false
	var pruneRes compaction.PruneResult
	if e.pruner != nil {
		nextHistory, res := e.pruner.PruneHistory(history)
		if res.CharsRemoved > 0 {
			history = nextHistory
			pruneRes = res
			pruned = true
		}
	}
	measurement, err := e.measureHistory(ctx, req, history)
	if err != nil {
		if pruned {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:      compaction.TriggerContextOverflow,
				ThreadID:     req.ThreadID,
				Target:       req.Target,
				Pruned:       pruneRes,
				TokensBefore: tokensBefore,
			})
		}
		return nil, history, pruned, err
	}
	rng, err := SelectCompactableRange(history, measurement, 0)
	if err != nil {
		if pruned {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:      compaction.TriggerContextOverflow,
				ThreadID:     req.ThreadID,
				Target:       req.Target,
				Pruned:       pruneRes,
				TokensBefore: tokensBefore,
			})
		}
		return nil, history, pruned, err
	}
	if rng == nil {
		if pruned {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:      compaction.TriggerContextOverflow,
				ThreadID:     req.ThreadID,
				Target:       req.Target,
				Pruned:       pruneRes,
				TokensBefore: tokensBefore,
			})
		}
		return nil, history, pruned, nil
	}
	attemptReq := req
	attemptReq.History = history
	res, err := e.CompactRegion(ctx, attemptReq, rng.Start, rng.End)
	if err != nil {
		if pruned {
			e.notifyCompacted(ctx, CompactionEvent{
				Trigger:      compaction.TriggerContextOverflow,
				ThreadID:     req.ThreadID,
				Target:       req.Target,
				Pruned:       pruneRes,
				TokensBefore: tokensBefore,
			})
		}
		return nil, history, pruned, err
	}
	e.notifyCompacted(ctx, CompactionEvent{
		Trigger:       compaction.TriggerContextOverflow,
		ThreadID:      req.ThreadID,
		Target:        req.Target,
		Result:        res,
		Pruned:        pruneRes,
		OriginalStart: res.Start,
		OriginalEnd:   res.End,
		TokensBefore:  tokensBefore,
	})
	return res, res.History, true, nil
}

func (e *Engine) notifyCompacted(ctx context.Context, event CompactionEvent) {
	if e.onCompacted != nil {
		e.onCompacted(ctx, event)
	}
}

func (e *Engine) resolveCapacity(ctx context.Context, req CompactRequest) (int, int, error) {
	contextWindow := req.ContextWindow
	reserved := req.ReservedCompletionTokens
	if e.resolveModelInfo != nil && (contextWindow <= 0 || reserved == 0) {
		info, err := e.resolveModelInfo(ctx, req.Target)
		if err != nil {
			return 0, 0, err
		}
		if contextWindow <= 0 {
			contextWindow = info.ContextWindow
		}
		if reserved == 0 && info.DefaultMaxTokens > 0 {
			reserved = info.DefaultMaxTokens
		}
	}
	if contextWindow <= 0 {
		targetKey := req.Target.Key()
		return 0, 0, &TargetPressureConfigError{
			TargetKey: targetKey,
			Message:   fmt.Sprintf("compaction-basic: no context capacity for %s", targetKey),
		}
	}
	return contextWindow, reserved, nil
}

func (e *Engine) resolveSummaryTarget(req CompactRequest, policy ResolvedTargetPolicy) ModelTarget {
	if policy.SummarizationProvider != "" && policy.SummarizationModel != "" {
		return ModelTarget{Provider: policy.SummarizationProvider, Model: policy.SummarizationModel}
	}
	if req.LastAnsweredTarget != nil && (req.LastAnsweredTarget.Provider != "" || req.LastAnsweredTarget.Model != "") {
		return *req.LastAnsweredTarget
	}
	e.mu.Lock()
	answered, ok := e.answeredTargets[req.ThreadID]
	e.mu.Unlock()
	if ok {
		return answered
	}
	return req.Target
}

func (e *Engine) acquireThread(threadID harness.ThreadID) error {
	if threadID == "" {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, active := e.activeThreads[threadID]; active {
		return fmt.Errorf("%w: thread %q", ErrCompactionInactive, threadID)
	}
	e.activeThreads[threadID] = struct{}{}
	return nil
}

func (e *Engine) releaseThread(threadID harness.ThreadID) {
	if threadID == "" {
		return
	}
	e.mu.Lock()
	delete(e.activeThreads, threadID)
	e.mu.Unlock()
}

func (e *Engine) warnPressureFailure(ctx context.Context, err error) {
	var cfgErr *TargetPressureConfigError
	if errors.As(err, &cfgErr) {
		e.mu.Lock()
		_, alreadyWarned := e.warnedTargets[cfgErr.TargetKey]
		if !alreadyWarned {
			e.warnedTargets[cfgErr.TargetKey] = struct{}{}
		}
		e.mu.Unlock()
		if alreadyWarned {
			return
		}
		e.warn(ctx, cfgErr.TargetKey, "step compaction configuration error", err)
		return
	}
	e.warn(ctx, "", "step compaction failed; continuing the turn", err)
}

func (e *Engine) warn(ctx context.Context, targetKey, msg string, err error) {
	if e.onWarn != nil {
		e.onWarn(ctx, targetKey, msg, err)
	}
}

func (e *Engine) measureHistory(ctx context.Context, req CompactRequest, history []harness.Message) (compaction.HistoryMeasurement, error) {
	if contextual, ok := e.meter.(compaction.ContextualTokenMeter); ok {
		return contextual.MeasureRequest(ctx, compaction.MeasureInput{
			ThreadID:        req.ThreadID,
			Provider:        req.Target.Provider,
			Model:           req.Target.Model,
			APIBackend:      req.APIBackend,
			Effort:          req.Effort,
			MaxOutputTokens: int64(req.ReservedCompletionTokens),
			Tools:           req.Tools,
			Prompt:          req.Prompt,
			History:         history,
		})
	}
	return e.meter.MeasureHistory(req.Prompt, history), nil
}
