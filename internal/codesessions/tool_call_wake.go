package codesessions

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	toolCallWakeFlushTimeout     = 2 * time.Second
	toolCallWakeFallbackPoll     = 200 * time.Millisecond
	toolCallPreparingRecheckBase = 200 * time.Millisecond
	toolCallPreparingRecheckMax  = 500 * time.Millisecond
)

type toolCallWakeOptions struct {
	wakeSubjects  []string
	abortSubjects []string
	wait          time.Duration
	initialCheck  time.Duration
	fallbackPoll  time.Duration
	onSubscribed  func(subscribed bool)
}

func (h *Handler) WithToolCallNotifications(connection *nats.Conn) *Handler {
	h.toolCallNotifications = connection
	return h
}

func (h *Handler) toolCallFallbackPollInterval() time.Duration {
	if h.toolCallFallbackPoll > 0 {
		return h.toolCallFallbackPoll
	}
	return toolCallWakeFallbackPoll
}

func (h *Handler) toolCallPreparingRecheckDelay(attempt int) time.Duration {
	base := toolCallPreparingRecheckBase
	maxDelay := toolCallPreparingRecheckMax
	if h.toolCallFallbackPoll > 0 {
		base = h.toolCallFallbackPoll
		maxDelay = max(base*3, base)
	}
	delay := min(base<<min(attempt, 2), maxDelay)
	jitterSpan := delay / 5
	if jitterSpan <= 0 {
		return delay
	}
	offset := time.Duration(rand.Int64N(int64(jitterSpan*2+1))) - jitterSpan
	return max(delay+offset, time.Millisecond)
}

func (h *Handler) toolCallWake(ctx context.Context, subjects []string, wait time.Duration) (func() bool, func()) {
	next, closeWait, _ := h.toolCallWakeWithOptions(ctx, toolCallWakeOptions{
		wakeSubjects: subjects,
		wait:         wait,
		fallbackPoll: h.toolCallFallbackPollInterval(),
	})
	return func() bool {
		woke, _ := next(0)
		return woke
	}, closeWait
}

func (h *Handler) subscribeToolCallWakeSubjects(ctx context.Context, opts toolCallWakeOptions, wake, abort chan struct{}) ([]*nats.Subscription, bool) {
	if h.toolCallNotifications == nil || (len(opts.wakeSubjects) == 0 && len(opts.abortSubjects) == 0) {
		return nil, false
	}
	var subscriptions []*nats.Subscription
	allOK := true
	subscribeTo := func(subjects []string, target chan struct{}) {
		for _, subject := range subjects {
			subscription, err := h.toolCallNotifications.Subscribe(subject, func(*nats.Msg) {
				select {
				case target <- struct{}{}:
				default:
				}
			})
			if err != nil || subscription == nil {
				allOK = false
				if h.logger != nil {
					h.logger.WarnContext(ctx, "tool call wake subscribe failed", "subject", subject, "error", err)
				}
				continue
			}
			subscriptions = append(subscriptions, subscription)
		}
	}
	subscribeTo(opts.wakeSubjects, wake)
	subscribeTo(opts.abortSubjects, abort)
	if allOK && len(subscriptions) > 0 {
		flushCtx, cancel := context.WithTimeout(ctx, toolCallWakeFlushTimeout)
		err := h.toolCallNotifications.FlushWithContext(flushCtx)
		cancel()
		if err != nil {
			allOK = false
			if h.logger != nil {
				h.logger.WarnContext(ctx, "tool call wake flush failed", "error", err)
			}
		}
	}
	if allOK && len(subscriptions) > 0 {
		return subscriptions, true
	}
	for _, subscription := range subscriptions {
		_ = subscription.Unsubscribe()
	}
	return nil, false
}

func (h *Handler) toolCallWakeWithOptions(ctx context.Context, opts toolCallWakeOptions) (func(time.Duration) (bool, bool), func(), bool) {
	wake := make(chan struct{}, 1)
	abort := make(chan struct{}, 1)
	subscriptions, subscribed := h.subscribeToolCallWakeSubjects(ctx, opts, wake, abort)
	if opts.onSubscribed != nil {
		opts.onSubscribed(subscribed)
	}
	deadline := time.Now().Add(opts.wait)
	timer := time.NewTimer(opts.wait)
	var initialTimer *time.Timer
	var initialCh <-chan time.Time
	if subscribed && opts.initialCheck > 0 && opts.initialCheck < opts.wait {
		initialTimer = time.NewTimer(opts.initialCheck)
		initialCh = initialTimer.C
	}
	var pollTicker *time.Ticker
	var pollCh <-chan time.Time
	if !subscribed && opts.fallbackPoll > 0 && opts.fallbackPoll < opts.wait {
		pollTicker = time.NewTicker(opts.fallbackPoll)
		pollCh = pollTicker.C
	}
	next := func(recheck time.Duration) (bool, bool) {
		select {
		case <-abort:
			return false, true
		default:
		}
		if ctx.Err() != nil || opts.wait <= 0 || !time.Now().Before(deadline) {
			return false, false
		}
		var recheckTimer *time.Timer
		var recheckCh <-chan time.Time
		if subscribed && recheck > 0 {
			recheckTimer = time.NewTimer(recheck)
			defer recheckTimer.Stop()
			recheckCh = recheckTimer.C
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-abort:
			return false, true
		case <-timer.C:
			return false, false
		case <-wake:
			if initialTimer != nil {
				initialTimer.Stop()
				initialCh = nil
			}
			return true, false
		case <-initialCh:
			initialCh = nil
			return true, false
		case <-recheckCh:
			return true, false
		case <-pollCh:
			return true, false
		}
	}
	closeWait := func() {
		timer.Stop()
		if initialTimer != nil {
			initialTimer.Stop()
		}
		if pollTicker != nil {
			pollTicker.Stop()
		}
		for _, subscription := range subscriptions {
			_ = subscription.Unsubscribe()
		}
	}
	return next, closeWait, subscribed
}

func (h *Handler) notifyToolCall(call db.SandboxToolCall) {
	if h.toolCallNotifications == nil {
		return
	}
	subject := "oma.tc." + call.UUID + ".done"
	switch {
	case call.State == "pending":
		subject = "oma.cs." + call.CodeSessionUUID + ".calls"
	case !toolCallDone(call.State):
		return
	}
	if err := h.toolCallNotifications.Publish(subject, nil); err != nil {
		h.logger.Warn("tool call notification failed", "call_uuid", call.UUID, "error", err)
	}
}

func (h *Handler) RunToolCallMaintenance(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			calls, err := h.db.ClaimDueSandboxToolCallFinalizations(ctx)
			if err != nil {
				h.logger.ErrorContext(ctx, "tool call finalization scan failed", "error", err)
			}
			for _, call := range calls {
				h.finalizeToolCall(ctx, call, false)
			}
			changes, err := h.db.SweepSandboxToolCalls(ctx)
			for _, call := range changes {
				h.notifyToolCall(call)
			}
			if err != nil {
				h.logger.ErrorContext(ctx, "tool call maintenance failed", "error", err)
			}
		}
	}
}
