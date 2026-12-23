package codesessions

import (
	"context"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const toolCallWakeFlushTimeout = 2 * time.Second

func (h *Handler) toolCallWake(ctx context.Context, subjects []string, wait time.Duration) (func() *nats.Msg, func()) {
	wake := make(chan *nats.Msg, 1)
	var subscriptions []*nats.Subscription
	if h.service.toolCallNotifications != nil {
		for _, subject := range subjects {
			subscription, _ := h.service.toolCallNotifications.Subscribe(subject, func(msg *nats.Msg) {
				select {
				case wake <- msg:
				default:
				}
			})
			if subscription != nil {
				subscriptions = append(subscriptions, subscription)
			}
		}
		if len(subscriptions) > 0 {
			flushCtx, cancel := context.WithTimeout(ctx, toolCallWakeFlushTimeout)
			_ = h.service.toolCallNotifications.FlushWithContext(flushCtx)
			cancel()
		}
	}
	timer := time.NewTimer(wait)
	next := func() *nats.Msg {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return nil
		case msg := <-wake:
			return msg
		}
	}
	closeWait := func() {
		timer.Stop()
		for _, subscription := range subscriptions {
			_ = subscription.Unsubscribe()
		}
	}
	return next, closeWait
}

func (h *Handler) notifyToolCall(call db.SandboxToolCall) {
	if toolCallDone(call.State) {
		h.publishHarnessToolEvent(call)
	}
	if h.service.toolCallNotifications == nil {
		return
	}
	subject := "oma.tc." + call.UUID + ".done"
	switch {
	case call.State == "pending" || call.State == "cancel_requested":
		subject = "oma.cs." + call.CodeSessionUUID + ".calls"
	case !toolCallDone(call.State):
		return
	}
	if err := h.service.toolCallNotifications.Publish(subject, nil); err != nil {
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
