package channels

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
)

type replyRunner struct {
	worker         *channelWorker
	presentation   db.ChannelRecord
	task           *channelReplyTask
	msg            *channelMessage
	reply          channelReply
	stream         channelReplyStream
	seen           map[string]struct{}
	closed         bool
	oauthCards     map[string]string
	dirty          bool
	lastUpdate     time.Time
	nextUpdateAt   time.Time
	updateFailures int
}

func newReplyRunner(worker *channelWorker, task *channelReplyTask, msg *channelMessage) *replyRunner {
	value := worker.cardValue(task, task.inputEventID, "stop", msg.UserID, "")
	value.ChatType = msg.ChatType
	presentation := worker.record
	if task.delivery != nil {
		presentation.IncludeThinking = task.delivery.IncludeThinking
		presentation.IncludeToolCalls = task.delivery.IncludeToolCalls
	}
	return &replyRunner{
		worker:       worker,
		presentation: presentation,
		task:         task,
		msg:          msg,
		reply:        channelReply{thinking: presentation.IncludeThinking, stopValue: &value, oauthOrigin: worker.supervisor.oauthOrigin},
		seen:         make(map[string]struct{}),
	}
}

func (w *channelWorker) streamReply(ctx context.Context, task *channelReplyTask, msg *channelMessage, apiKey string) (resultErr error) {
	runner := newReplyRunner(w, task, msg)
	task.runner = runner
	defer func() { resultErr = errors.Join(resultErr, runner.close(ctx)) }()
	if !task.listener {
		if err := runner.open(ctx); err != nil {
			return err
		}
	}
	if !w.sessionBound(ctx, task) {
		return nil
	}
	if w.supervisor.subscribeEvents == nil {
		return errChannelSubscriptionUnavailable
	}
	cursor := task.inputEventID
	waitForInput := cursor != "" && !task.listener
	for {
		if !w.sessionBound(ctx, task) {
			return nil
		}
		sub, err := w.supervisor.subscribeEvents(ctx, apiKey, task.sessionID, sessions.StreamOptions{AfterEventID: cursor, WaitForInput: waitForInput, DeltaTypes: map[string]struct{}{"agent.message": {}, "agent.thinking": {}}})
		if err != nil {
			return err
		}
		done, nextCursor, started, err := runner.receiveSubscription(ctx, sub, cursor, waitForInput)
		sub.Close()
		cursor, waitForInput = nextCursor, !started && waitForInput
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-w.supervisor.shutdown:
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (r *replyRunner) receiveSubscription(ctx context.Context, sub SessionEventSubscription, cursor string, waitForInput bool) (bool, string, bool, error) {
	started := !waitForInput
	ticker := time.NewTicker(channelPreviewUpdateInterval)
	defer ticker.Stop()
	lastMaintenance := time.Now()
	for {
		event, err := sub.ReceiveUntil(ctx, ticker.C)
		if errors.Is(err, sessions.ErrStreamHeartbeat) {
			if err := r.flushHeartbeat(ctx); err != nil {
				return false, cursor, started, err
			}
			if time.Since(lastMaintenance) < channelReplyMaintenanceInterval {
				continue
			}
			lastMaintenance = time.Now()
			if !r.worker.sessionBound(ctx, r.task) {
				return true, cursor, started, nil
			}
			if r.task.delivery != nil && time.Since(r.task.deliveryRenewedAt) > 10*time.Second {
				if err := r.worker.renewReplyDelivery(ctx, r.task); err != nil {
					return false, cursor, started, err
				}
			}
			select {
			case <-r.worker.supervisor.shutdown:
				return true, cursor, started, nil
			default:
			}
			continue
		}
		if errors.Is(err, sessions.ErrStreamReset) || errors.Is(err, io.EOF) {
			r.resetPreviews()
			return false, cursor, started, nil
		}
		if err != nil {
			return false, cursor, started, err
		}
		if event.EventType == "event_start" || event.EventType == "event_delta" {
			if err := r.consumePreview(ctx, event); err != nil {
				return false, cursor, started, err
			}
			continue
		}
		var value omaEvent
		if err := json.Unmarshal(event.Payload, &value); err != nil {
			return false, cursor, started, err
		}
		value.ID, value.Type = event.ExternalID, event.EventType
		value.ProcessedAt = []byte("null")
		if !event.ProcessedAt.IsZero() {
			value.ProcessedAt, err = json.Marshal(event.ProcessedAt)
			if err != nil {
				return false, cursor, started, err
			}
		}
		if value.ID == r.task.inputEventID {
			r.reply.startedAt = event.ProcessedAt
			started = true
			continue
		}
		done, err := r.consumeEventWithReplay(ctx, value, event.Replaying)
		if err != nil || done {
			return done, cursor, started, err
		}
		if value.Type != "user.message" || !event.ProcessedAt.IsZero() {
			cursor = value.ID
		}
	}
}

func (r *replyRunner) open(ctx context.Context) error {
	if r.stream != nil {
		return nil
	}
	opened, err := r.worker.openReply(ctx, r.task, r.msg)
	if err != nil {
		return err
	}
	r.stream = opened
	if isDirectTopicScope(r.msg.ChatType, r.task.scopeKey) {
		r.msg.ThreadReplyTo = opened.Receipt()
	}
	if r.task.delivery != nil && r.task.delivery.ArtifactDelivery != "" {
		var receipts channelArtifactDelivery
		if err := json.Unmarshal([]byte(r.task.delivery.ArtifactDelivery), &receipts); err != nil {
			return err
		}
		r.oauthCards = receipts.OAuthCards
	}
	if r.task.delivery != nil {
		r.presentation.IncludeThinking = r.task.delivery.IncludeThinking
		r.presentation.IncludeToolCalls = r.task.delivery.IncludeToolCalls
	}
	if r.task.resumed && !r.dirty {
		return nil
	}
	return r.update(ctx)
}

func (r *replyRunner) close(ctx context.Context) error {
	if r.stream == nil || r.closed {
		return nil
	}
	r.closed = true
	return r.stream.Close(context.WithoutCancel(ctx))
}

func (r *replyRunner) consumeEvent(ctx context.Context, event omaEvent) (bool, error) {
	return r.consumeEventWithReplay(ctx, event, false)
}

func (r *replyRunner) consumeEventWithReplay(ctx context.Context, event omaEvent, replaying bool) (bool, error) {
	if r.task.inputEventID != "" && event.Type == "user.message" {
		if event.ID == r.task.inputEventID {
			return false, nil
		}
		own := channelOwnsInput(r.worker.record, r.msg.ChatID, event)
		if own && (len(event.ProcessedAt) == 0 || string(event.ProcessedAt) == "null") {
			return false, nil
		}
		r.reply.endedAt = event.processedTime()
		r.task.terminal = true
		if err := r.settleOAuthCards(ctx, event); err != nil {
			return false, err
		}
		if !own {
			r.task.normalEnd = false
			r.reply.status = "已暂停"
			r.reply.finish(channelForeignInputMessage)
			if r.stream == nil {
				return true, r.open(ctx)
			}
			return true, r.update(ctx)
		}
		r.task.normalEnd = !r.reply.interrupted
		r.reply.status = "已完成"
		if r.reply.interrupted {
			r.reply.status = "已停止"
		}
		r.reply.finish("")
		if r.stream != nil {
			return true, r.update(ctx)
		}
		return true, nil
	}
	if _, ok := r.seen[event.ID]; ok {
		return false, nil
	}
	r.seen[event.ID] = struct{}{}
	if terminalEvent(event) {
		r.reply.endedAt = event.processedTime()
		r.task.terminal = true
		r.task.normalEnd = event.Type == "session.status_idle" && stopReason(event) == "end_turn" && !r.reply.interrupted
	}
	if err := r.writeEvent(ctx, event, replaying); err != nil {
		return false, err
	}
	if terminalEvent(event) {
		return true, nil
	}
	return false, nil
}

func (r *replyRunner) write(ctx context.Context, event omaEvent) error {
	return r.writeEvent(ctx, event, false)
}

func (r *replyRunner) writeEvent(ctx context.Context, event omaEvent, replaying bool) error {
	switch event.Type {
	case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
		r.task.usedTools = true
	}
	if err := r.settleOAuthCards(ctx, event); err != nil {
		return err
	}
	_, changed := r.reply.consume(r.presentation, event)
	if !changed {
		return nil
	}
	r.dirty = true
	mustFlush := terminalEvent(event) || (!replaying && (event.Type == "user.interrupt" || len(r.reply.interactions) > 0))
	if mustFlush {
		if err := r.open(ctx); err != nil {
			return err
		}
		return r.update(ctx)
	}
	if replaying {
		return nil
	}
	if r.stream == nil {
		return r.open(ctx)
	}
	return r.maybeUpdate(ctx)
}

func (r *replyRunner) flushHeartbeat(ctx context.Context) error {
	if !r.dirty {
		return nil
	}
	if r.stream == nil {
		return r.open(ctx)
	}
	if r.reply.ended || len(r.reply.interactions) > 0 {
		return r.update(ctx)
	}
	return r.maybeUpdate(ctx)
}

func (r *replyRunner) maybeUpdate(ctx context.Context) error {
	if !r.dirty || r.stream == nil {
		return nil
	}
	if !r.lastUpdate.IsZero() && time.Since(r.lastUpdate) < channelPreviewUpdateInterval {
		return nil
	}
	if r.updateFailures > 0 && time.Now().Before(r.nextUpdateAt) {
		return nil
	}
	return r.tryUpdate(ctx)
}

func (r *replyRunner) tryUpdate(ctx context.Context) error {
	view := r.reply.view()
	if err := r.detachOAuthCard(ctx, &view); err != nil {
		return err
	}
	if err := r.stream.Update(ctx, view); err != nil {
		if ctx.Err() != nil || errors.Is(err, db.ErrInvalidState) || errors.Is(err, contracts.ErrReplyUpdatePermanent) {
			return err
		}
		r.updateFailures++
		r.nextUpdateAt = time.Now().Add(intermediateUpdateBackoff(r.updateFailures))
		return nil
	}
	r.markUpdated()
	return nil
}

func (r *replyRunner) update(ctx context.Context) error {
	view := r.reply.view()
	if err := r.detachOAuthCard(ctx, &view); err != nil {
		return err
	}
	if view.Ended && r.task.normalEnd && hasFinalTextBlock(view) {
		if notifier, ok := r.worker.adapter.(contracts.FinalReplyNotifier); ok {
			if err := updateChannelReply(ctx, r.stream, processSummaryView(view)); err != nil {
				return err
			}
			if err := r.deliverFinalReply(ctx, notifier, view); err != nil {
				if durable, ok := r.stream.(*durableReplyStream); ok {
					durable.finalAccepted = false
				}
				return err
			}
			r.markUpdated()
			return nil
		}
	}
	if err := updateChannelReply(ctx, r.stream, view); err != nil {
		return err
	}
	r.markUpdated()
	return nil
}

func (r *replyRunner) deliverFinalReply(ctx context.Context, notifier contracts.FinalReplyNotifier, view contracts.Reply) error {
	if r.task.delivery != nil && r.task.delivery.ArtifactDelivery != "" {
		var artifacts channelArtifactDelivery
		if json.Unmarshal([]byte(r.task.delivery.ArtifactDelivery), &artifacts) == nil && artifacts.FinalMessageID != "" {
			return nil
		}
	}
	finalView := view
	finalView.DeliveryKey = finalReplyDeliveryKey(r.task.inputEventID)
	finalView.StopValue = nil
	finalView.Interactions = nil
	messageID, err := sendFinalReplyWithRetry(ctx, notifier, r.msg, finalView)
	if err != nil {
		return err
	}
	if r.task.delivery != nil && messageID != "" {
		var artifacts channelArtifactDelivery
		if r.task.delivery.ArtifactDelivery == "" || json.Unmarshal([]byte(r.task.delivery.ArtifactDelivery), &artifacts) == nil {
			artifacts.FinalMessageID = messageID
			_ = r.worker.saveArtifactDelivery(ctx, r.task, &artifacts)
		}
	}
	return nil
}

func sendFinalReplyWithRetry(ctx context.Context, notifier contracts.FinalReplyNotifier, msg *channelMessage, view contracts.Reply) (string, error) {
	for attempt := range channelAskAttempts {
		id, err := notifier.SendFinalReply(ctx, msg, view)
		if err == nil {
			return id, nil
		}
		if errors.Is(err, contracts.ErrReplyUpdatePermanent) || attempt == channelAskAttempts-1 {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(channelAskRetryBase * time.Duration(1<<attempt)):
		}
	}
	return "", nil
}

func hasFinalTextBlock(view contracts.Reply) bool {
	for _, block := range view.Blocks {
		if block.Tool == nil && strings.TrimSpace(block.Text) != "" {
			return true
		}
	}
	return false
}

func finalReplyDeliveryKey(inputEventID string) string {
	if inputEventID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("final:" + inputEventID))
	return fmt.Sprintf("final-%x", sum[:16])
}

func processSummaryView(view contracts.Reply) contracts.Reply {
	summary := view
	tools := make([]contracts.ReplyBlock, 0, len(view.Blocks))
	for _, block := range view.Blocks {
		if block.Tool != nil {
			tools = append(tools, block)
		}
	}
	summary.Blocks = tools
	return summary
}

func (r *replyRunner) markUpdated() {
	now := time.Now()
	r.lastUpdate = now
	r.nextUpdateAt = now.Add(channelPreviewUpdateInterval)
	r.updateFailures = 0
	r.dirty = false
}

func intermediateUpdateBackoff(failures int) time.Duration {
	shift := min(max(failures-1, 0), 4)
	delay := time.Second << shift
	return min(delay, 10*time.Second)
}

func updateChannelReply(ctx context.Context, stream channelReplyStream, view contracts.Reply) error {
	for attempt := range channelAskAttempts {
		err := stream.Update(ctx, view)
		if err == nil {
			return nil
		}
		if errors.Is(err, contracts.ErrReplyUpdatePermanent) || errors.Is(err, db.ErrInvalidState) {
			return err
		}
		if attempt == channelAskAttempts-1 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(channelAskRetryBase * time.Duration(1<<attempt)):
		}
	}
	return nil
}

func terminalEvent(event omaEvent) bool {
	switch event.Type {
	case "session.status_idle":
		reason := stopReason(event)
		return reason == "end_turn" || reason == "interrupted" || reason == "retries_exhausted"
	case "session.status_terminated", "session.error":
		return true
	default:
		return false
	}
}

func (r *replyRunner) consumeHistory(ctx context.Context, events []omaEvent) (bool, error) {
	started := r.task.inputEventID == ""
	for _, event := range events {
		if !started {
			if event.ID == r.task.inputEventID && string(event.ProcessedAt) != "null" {
				r.reply.startedAt = event.processedTime()
				started = true
			}
			continue
		}
		done, err := r.consumeEventWithReplay(ctx, event, true)
		if err != nil || done {
			return done, err
		}
	}
	return false, nil
}

func (event omaEvent) processedTime() time.Time {
	var at time.Time
	if err := json.Unmarshal(event.ProcessedAt, &at); err != nil {
		return time.Time{}
	}
	return at
}
