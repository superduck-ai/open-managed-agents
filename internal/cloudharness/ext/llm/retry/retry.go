package retry

import (
	"cmp"
	"context"
	cryptorand "crypto/rand"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

const (
	ExtensionName   = "llm-retry"
	DefaultPriority = 300
)

type RetryState struct {
	Provider  string `json:"provider"`
	PolicyKey string `json:"policy_key"`
	RetryID   string `json:"retry_id"`
	Retry     int    `json:"retry"`
}

type RetryEvent struct {
	ThreadID   harness.ThreadID
	Provider   string
	ModelID    string
	Attempt    int
	RetryID    string
	Retry      int
	MaxRetries int
	Mode       llm.RetryMode
	Delay      time.Duration
	Failure    llm.Failure
}

type DeferredRetryError struct {
	Delay time.Duration
	Event RetryEvent
	State RetryState
	Cause error
}

func (e *DeferredRetryError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("llm retry deferred for %s (retry=%d): %v", e.Delay, e.State.Retry, e.Cause)
	}
	return fmt.Sprintf("llm retry deferred for %s (retry=%d)", e.Delay, e.State.Retry)
}

func (e *DeferredRetryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type PolicyResolver func(ctx context.Context, req harness.ModelErrorRequest) (llm.RetryPolicy, bool)

type Options struct {
	Name              string
	Priority          int
	Policy            *llm.RetryPolicy
	ResolvePolicy     PolicyResolver
	AllowStreamed     bool
	InlineMaxDelay    time.Duration
	NewRetryID        func() string
	Now               func() time.Time
	Random            func() float64
	Sleep             func(ctx context.Context, d time.Duration) error
	LoadState         func(ctx context.Context, threadID harness.ThreadID) (RetryState, bool)
	SaveState         func(ctx context.Context, threadID harness.ThreadID, state RetryState) error
	OnRetryScheduled  func(ctx context.Context, event RetryEvent)
	OnRetryStarted    func(ctx context.Context, event RetryEvent)
	OnDownstreamError func(ctx context.Context, req harness.ModelErrorRequest, err error)
}

type Extension struct {
	name              string
	priority          int
	policy            llm.RetryPolicy
	resolvePolicy     PolicyResolver
	allowStreamed     bool
	inlineMaxDelay    time.Duration
	newRetryID        func() string
	now               func() time.Time
	random            func() float64
	sleep             func(ctx context.Context, d time.Duration) error
	loadState         func(ctx context.Context, threadID harness.ThreadID) (RetryState, bool)
	saveState         func(ctx context.Context, threadID harness.ThreadID, state RetryState) error
	onRetryScheduled  func(ctx context.Context, event RetryEvent)
	onRetryStarted    func(ctx context.Context, event RetryEvent)
	onDownstreamError func(ctx context.Context, req harness.ModelErrorRequest, err error)

	mu     sync.Mutex
	states map[harness.ThreadID]map[string]RetryState
}

func New(opts Options) (*Extension, error) {
	name := cmp.Or(opts.Name, ExtensionName)
	priority := opts.Priority
	if priority == 0 {
		priority = DefaultPriority
	}
	policy := llm.DefaultRetryPolicy()
	if opts.Policy != nil {
		resolved, err := normalizePolicy(*opts.Policy)
		if err != nil {
			return nil, err
		}
		policy = resolved
	}
	newRetryIDFn := opts.NewRetryID
	if newRetryIDFn == nil {
		newRetryIDFn = defaultRetryID
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	randomFn := opts.Random
	if randomFn == nil {
		randomFn = rand.Float64
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	return &Extension{
		name:              name,
		priority:          priority,
		policy:            policy,
		resolvePolicy:     opts.ResolvePolicy,
		allowStreamed:     opts.AllowStreamed,
		inlineMaxDelay:    opts.InlineMaxDelay,
		newRetryID:        newRetryIDFn,
		now:               nowFn,
		random:            randomFn,
		sleep:             sleepFn,
		loadState:         opts.LoadState,
		saveState:         opts.SaveState,
		onRetryScheduled:  opts.OnRetryScheduled,
		onRetryStarted:    opts.OnRetryStarted,
		onDownstreamError: opts.OnDownstreamError,
		states:            make(map[harness.ThreadID]map[string]RetryState),
	}, nil
}

func defaultRetryID() string {
	var raw [16]byte
	if _, err := cryptorand.Read(raw[:]); err != nil {
		return fmt.Sprintf("retry-%d", time.Now().UnixNano())
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func normalizePolicy(policy llm.RetryPolicy) (llm.RetryPolicy, error) {
	jitter := policy.JitterRatio
	cfg := llm.RetryPolicyConfig{
		Mode:           policy.Mode,
		RetryableCodes: slices.Clone(policy.RetryableCodes),
		Backoff: llm.BackoffConfig{
			InitialDelay: policy.InitialDelay,
			MaxDelay:     policy.MaxDelay,
			JitterRatio:  &jitter,
		},
	}
	if policy.Mode == "" || policy.Mode == llm.RetryModeNormal {
		maxRetries := policy.MaxRetries
		cfg.MaxRetries = &maxRetries
	}
	return llm.ResolveRetryPolicy(&cfg)
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *Extension) Name() string {
	return e.name
}

func (e *Extension) Register(b *harness.ExtensionBuilder) error {
	b.UsePreStep(e.name, e.priority, e.preStepMiddleware)
	b.UsePostModel(e.name, e.priority, e.postModelMiddleware)
	b.UseModelError(e.name, e.priority, e.modelErrorMiddleware)
	return nil
}

func (e *Extension) preStepMiddleware(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
	e.clearThread(req.ThreadID)
	return next(ctx, req)
}

func (e *Extension) postModelMiddleware(ctx context.Context, req harness.PostModelRequest, next harness.PostModelNext) (harness.PostModelDecision, error) {
	e.clearThread(req.ThreadID)
	return next(ctx, req)
}

func (e *Extension) modelErrorMiddleware(ctx context.Context, req harness.ModelErrorRequest, next harness.ModelErrorNext) (harness.ModelErrorDecision, error) {
	if ctx.Err() != nil {
		return next(ctx, req)
	}
	if req.Attempt == 0 {
		e.seedThreadState(ctx, req.ThreadID)
	}
	if req.Streamed && !e.allowStreamed {
		return next(ctx, req)
	}
	policy, ok := e.policyForRequest(ctx, req)
	if !ok {
		return next(ctx, req)
	}
	failure := extractFailure(req.Error)
	if failure.Code == llm.CodeAborted {
		return next(ctx, req)
	}
	if policy.Mode == llm.RetryModeAlways {
		decision, err := next(ctx, req)
		if ctx.Err() != nil {
			return propagateDecision(req, ctx.Err()), nil
		}
		if err != nil && e.onDownstreamError != nil {
			e.onDownstreamError(ctx, req, err)
		}
		if err == nil && decision.Action == harness.ModelErrorRetry {
			return decision, nil
		}
	} else if policy.MaxRetries <= 0 || !policy.AllowsCode(failure.Code) {
		return next(ctx, req)
	}

	policyKey := policy.Key()
	stateKey := stateBucketKey(req.Provider, policyKey)
	prev := e.stateFor(req.ThreadID, stateKey)
	if policy.Mode == llm.RetryModeNormal && prev.Retry >= policy.MaxRetries {
		return next(ctx, req)
	}

	retryNum := prev.Retry + 1
	delay, ok := policy.ResolveDelay(retryNum, failure.RetryAfter, e.random)
	if !ok {
		return next(ctx, req)
	}
	retryID := prev.RetryID
	if retryID == "" {
		retryID = e.newRetryID()
	}
	nextState := RetryState{
		Provider:  req.Provider,
		PolicyKey: policyKey,
		RetryID:   retryID,
		Retry:     retryNum,
	}
	event := RetryEvent{
		ThreadID:   req.ThreadID,
		Provider:   req.Provider,
		ModelID:    req.ModelID,
		Attempt:    req.Attempt,
		RetryID:    retryID,
		Retry:      retryNum,
		MaxRetries: policy.MaxRetries,
		Mode:       policy.Mode,
		Delay:      delay,
		Failure:    failure,
	}
	if e.onRetryScheduled != nil {
		e.onRetryScheduled(ctx, event)
	}
	if req.RequiresSettlement || (e.inlineMaxDelay > 0 && delay > e.inlineMaxDelay) {
		e.setState(req.ThreadID, stateKey, nextState)
		return propagateDecision(req, &DeferredRetryError{
			Delay: delay,
			Event: event,
			State: nextState,
			Cause: req.Error,
		}), nil
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && deadline.Sub(e.now()) < delay {
		if policy.Mode == llm.RetryModeAlways {
			return propagateDecision(req, req.Error), nil
		}
		return next(ctx, req)
	}
	if e.saveState != nil {
		_ = e.saveState(ctx, req.ThreadID, nextState)
	}
	if sleepErr := e.sleep(ctx, delay); sleepErr != nil || ctx.Err() != nil {
		return propagateDecision(req, cmp.Or(ctx.Err(), sleepErr)), nil
	}
	e.setState(req.ThreadID, stateKey, nextState)
	if e.onRetryStarted != nil {
		e.onRetryStarted(ctx, event)
	}
	return harness.ModelErrorDecision{
		Action:  harness.ModelErrorRetry,
		History: req.History,
		Prompt:  req.Prompt,
	}, nil
}

func propagateDecision(req harness.ModelErrorRequest, err error) harness.ModelErrorDecision {
	return harness.ModelErrorDecision{
		Action:  harness.ModelErrorPropagate,
		History: req.History,
		Prompt:  req.Prompt,
		Err:     err,
	}
}

func stateBucketKey(provider, policyKey string) string {
	return provider + "\x00" + policyKey
}

func (e *Extension) seedThreadState(ctx context.Context, threadID harness.ThreadID) {
	e.clearThread(threadID)
	if e.loadState == nil {
		return
	}
	persisted, ok := e.loadState(ctx, threadID)
	if !ok || persisted.Retry <= 0 {
		return
	}
	e.setState(threadID, stateBucketKey(persisted.Provider, persisted.PolicyKey), persisted)
}

func (e *Extension) policyForRequest(ctx context.Context, req harness.ModelErrorRequest) (llm.RetryPolicy, bool) {
	if e.resolvePolicy == nil {
		return e.policy, true
	}
	resolved, ok := e.resolvePolicy(ctx, req)
	if !ok {
		return llm.RetryPolicy{}, false
	}
	normalized, err := normalizePolicy(resolved)
	if err != nil {
		return llm.RetryPolicy{}, false
	}
	return normalized, true
}

func extractFailure(err error) llm.Failure {
	if failure, ok := llm.FailureOf(err); ok {
		if failure.Code == "" {
			failure.Code = llm.CodeUnknown
		}
		return failure
	}
	code := llm.CodeOf(err)
	if code == "" {
		code = llm.CodeUnknown
	}
	var msg string
	if err != nil {
		msg = err.Error()
	}
	return llm.Failure{
		Code:    code,
		Message: msg,
	}
}

func (e *Extension) clearThread(threadID harness.ThreadID) {
	e.mu.Lock()
	delete(e.states, threadID)
	e.mu.Unlock()
}

func (e *Extension) stateFor(threadID harness.ThreadID, stateKey string) RetryState {
	e.mu.Lock()
	defer e.mu.Unlock()
	threadStates := e.states[threadID]
	if threadStates == nil {
		return RetryState{}
	}
	return threadStates[stateKey]
}

func (e *Extension) setState(threadID harness.ThreadID, stateKey string, state RetryState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	threadStates := e.states[threadID]
	if threadStates == nil {
		threadStates = make(map[string]RetryState)
		e.states[threadID] = threadStates
	}
	threadStates[stateKey] = state
}
