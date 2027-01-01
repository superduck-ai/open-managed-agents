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
	subject      string
	wait         time.Duration
	initialCheck time.Duration
	onSubscribed func(subscribed bool)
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

func (h *Handler) subscribeToolCallWake(ctx context.Context, subject string, wake chan struct{}) (*nats.Subscription, bool) {
	if h.toolCallNotifications == nil || subject == "" {
		return nil, false
	}
	subscription, err := h.toolCallNotifications.Subscribe(subject, func(*nats.Msg) {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	if err != nil || subscription == nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "tool call wake subscribe failed", "subject", subject, "error", err)
		}
		return nil, false
	}
	flushCtx, cancel := context.WithTimeout(ctx, toolCallWakeFlushTimeout)
	flushErr := h.toolCallNotifications.FlushWithContext(flushCtx)
	cancel()
	if flushErr != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "tool call wake flush failed", "error", flushErr)
		}
		_ = subscription.Unsubscribe()
		return nil, false
	}
	return subscription, true
}

func (h *Handler) toolCallWake(ctx context.Context, opts toolCallWakeOptions) (func(time.Duration) bool, func(), bool) {
	wake := make(chan struct{}, 1)
	subscription, subscribed := h.subscribeToolCallWake(ctx, opts.subject, wake)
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
	fallbackPoll := h.toolCallFallbackPollInterval()
	if !subscribed && fallbackPoll > 0 && fallbackPoll < opts.wait {
		pollTicker = time.NewTicker(fallbackPoll)
		pollCh = pollTicker.C
	}
	next := func(recheck time.Duration) bool {
		if ctx.Err() != nil || opts.wait <= 0 || !time.Now().Before(deadline) {
			return false
		}
		var recheckCh <-chan time.Time
		if subscribed && recheck > 0 {
			recheckTimer := time.NewTimer(recheck)
			defer recheckTimer.Stop()
			recheckCh = recheckTimer.C
		}
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-wake:
			if initialTimer != nil {
				initialTimer.Stop()
				initialCh = nil
			}
			return true
		case <-initialCh:
			initialCh = nil
			return true
		case <-recheckCh:
			return true
		case <-pollCh:
			return true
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
		if subscription != nil {
			_ = subscription.Unsubscribe()
		}
	}
	return next, closeWait, subscribed
}

func (h *Handler) notifySandboxToolCallReady(sandboxUUID string) bool {
	if h.toolCallNotifications == nil || sandboxUUID == "" {
		return false
	}
	if err := h.toolCallNotifications.Publish("oma.sbx."+sandboxUUID+".ready", nil); err != nil {
		if h.logger != nil {
			h.logger.Warn("sandbox tool call ready notification failed", "sandbox_id", sandboxUUID, "error", err)
		}
		return false
	}
	return true
}

func (h *Handler) scheduleDelayedToolCallReadyTouch(scope db.SandboxToolCallScope) {
	if h.db == nil || scope.SandboxUUID == "" {
		return
	}
	time.AfterFunc(100*time.Millisecond, func() {
		touchCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.db.TouchSandboxToolCallReady(touchCtx, scope)
	})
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
