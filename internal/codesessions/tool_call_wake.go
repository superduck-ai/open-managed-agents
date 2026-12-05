package codesessions

import (
	"context"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const toolCallWakeFlushTimeout = 2 * time.Second

func (h *Handler) WithToolCallNotifications(connection *nats.Conn) *Handler {
	h.toolCallNotifications = connection
	return h
}

func (h *Handler) toolCallWake(ctx context.Context, subjects []string, wait time.Duration) (func() bool, func()) {
	next, closeWait := h.toolCallWakeWithAbort(ctx, subjects, nil, wait)
	return func() bool {
		woke, _ := next()
		return woke
	}, closeWait
}

func (h *Handler) toolCallWakeWithAbort(ctx context.Context, wakeSubjects, abortSubjects []string, wait time.Duration) (func() (bool, bool), func()) {
	return h.toolCallWakeWithAbortAndInitialCheck(ctx, wakeSubjects, abortSubjects, wait, 0)
}

func (h *Handler) toolCallWakeWithAbortAndInitialCheck(ctx context.Context, wakeSubjects, abortSubjects []string, wait, initialCheck time.Duration) (func() (bool, bool), func()) {
	return h.toolCallWakeWithAbortInitialCheckAndHook(ctx, wakeSubjects, abortSubjects, wait, initialCheck, nil)
}

func (h *Handler) toolCallWakeWithAbortInitialCheckAndHook(ctx context.Context, wakeSubjects, abortSubjects []string, wait, initialCheck time.Duration, onSubscribed func()) (func() (bool, bool), func()) {
	wake := make(chan struct{}, 1)
	abort := make(chan struct{}, 1)
	var subscriptions []*nats.Subscription
	if h.toolCallNotifications != nil {
		subscribeTo := func(subjects []string, target chan struct{}) {
			for _, subject := range subjects {
				subscription, _ := h.toolCallNotifications.Subscribe(subject, func(*nats.Msg) {
					select {
					case target <- struct{}{}:
					default:
					}
				})
				if subscription != nil {
					subscriptions = append(subscriptions, subscription)
				}
			}
		}
		subscribeTo(wakeSubjects, wake)
		subscribeTo(abortSubjects, abort)
		if onSubscribed != nil {
			onSubscribed()
		}
		if len(subscriptions) > 0 {
			flushCtx, cancel := context.WithTimeout(ctx, toolCallWakeFlushTimeout)
			_ = h.toolCallNotifications.FlushWithContext(flushCtx)
			cancel()
		}
	} else if onSubscribed != nil {
		onSubscribed()
	}
	timer := time.NewTimer(wait)
	var initialTimer *time.Timer
	var initialCh <-chan time.Time
	if initialCheck > 0 && initialCheck < wait {
		initialTimer = time.NewTimer(initialCheck)
		initialCh = initialTimer.C
	}
	next := func() (bool, bool) {
		select {
		case <-abort:
			return false, true
		default:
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
		}
	}
	closeWait := func() {
		timer.Stop()
		if initialTimer != nil {
			initialTimer.Stop()
		}
		for _, subscription := range subscriptions {
			_ = subscription.Unsubscribe()
		}
	}
	return next, closeWait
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
				h.finalizeToolCall(ctx, call, db.SandboxToolCallScope{OrganizationUUID: call.OrganizationUUID, WorkspaceUUID: call.WorkspaceUUID}, false)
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
