package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	toolEventVersion           = 1
	toolEventFetchWait         = 2 * time.Second
	toolEventAckTimeout        = 5 * time.Second
	toolEventDefaultRetryDelay = time.Second
	toolEventMaxRetryDelay     = 5 * time.Second
	toolEventConcurrency       = 8
)

type toolEventEnvelope struct {
	Version          int       `json:"version"`
	Kind             string    `json:"kind"`
	Pool             string    `json:"pool,omitempty"`
	OrganizationUUID string    `json:"organization_uuid"`
	WorkspaceUUID    string    `json:"workspace_uuid"`
	SessionUUID      string    `json:"session_uuid"`
	ThreadUUID       string    `json:"thread_uuid"`
	CodeSessionUUID  string    `json:"code_session_uuid"`
	CallUUID         string    `json:"call_uuid"`
	ToolUUID         string    `json:"tool_uuid"`
	ToolName         string    `json:"tool_name"`
	Attempt          int       `json:"attempt"`
	State            string    `json:"state"`
	ResultBytes      int64     `json:"result_bytes,omitempty"`
	ResultSHA256     string    `json:"result_sha256,omitempty"`
	OccurredAt       time.Time `json:"occurred_at"`
}

func toolEventMessageID(callUUID, kind string) string {
	return "tool_event:" + callUUID + ":" + kind
}

func (e toolEventEnvelope) validate() error {
	if e.Version != toolEventVersion {
		return fmt.Errorf("unsupported harness tool event version %d", e.Version)
	}
	if e.Kind != db.HarnessToolEventKindTerminal {
		return errors.New("unsupported harness tool event kind")
	}
	for _, id := range []string{
		e.OrganizationUUID, e.WorkspaceUUID, e.SessionUUID,
		e.ThreadUUID, e.CodeSessionUUID, e.CallUUID, e.ToolUUID,
	} {
		if !canonicalUUID(id) {
			return errors.New("invalid harness tool event scope")
		}
	}
	if e.State == "" {
		return errors.New("missing harness tool event state")
	}
	return nil
}

func (e toolEventEnvelope) event() db.HarnessToolEvent {
	return db.HarnessToolEvent{
		Kind:             e.Kind,
		Pool:             e.Pool,
		OrganizationUUID: e.OrganizationUUID,
		WorkspaceUUID:    e.WorkspaceUUID,
		SessionUUID:      e.SessionUUID,
		ThreadUUID:       e.ThreadUUID,
		CodeSessionUUID:  e.CodeSessionUUID,
		CallUUID:         e.CallUUID,
		ToolUUID:         e.ToolUUID,
		ToolName:         e.ToolName,
		Attempt:          e.Attempt,
		State:            e.State,
		ResultBytes:      e.ResultBytes,
		ResultSHA256:     e.ResultSHA256,
		OccurredAt:       e.OccurredAt,
	}
}

func decodeToolEvent(data []byte) (toolEventEnvelope, error) {
	var envelope toolEventEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return toolEventEnvelope{}, errors.New("invalid harness tool event message")
	}
	return envelope, envelope.validate()
}

func (q *Queue) PublishToolEvent(ctx context.Context, event db.HarnessToolEvent) error {
	if q == nil || q.js == nil {
		return nil
	}
	occurredAt := event.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}
	envelope := toolEventEnvelope{
		Version:          toolEventVersion,
		Kind:             event.Kind,
		Pool:             event.Pool,
		OrganizationUUID: event.OrganizationUUID,
		WorkspaceUUID:    event.WorkspaceUUID,
		SessionUUID:      event.SessionUUID,
		ThreadUUID:       event.ThreadUUID,
		CodeSessionUUID:  event.CodeSessionUUID,
		CallUUID:         event.CallUUID,
		ToolUUID:         event.ToolUUID,
		ToolName:         event.ToolName,
		Attempt:          event.Attempt,
		State:            event.State,
		ResultBytes:      event.ResultBytes,
		ResultSHA256:     event.ResultSHA256,
		OccurredAt:       occurredAt.Truncate(time.Microsecond),
	}
	if err := envelope.validate(); err != nil {
		return err
	}
	payload, err := marshalJSONPayload(envelope)
	if err != nil {
		return err
	}
	subject := toolEventSubject(envelope.SessionUUID, envelope.ThreadUUID, envelope.CallUUID, envelope.Kind)
	return publishWithDedup(ctx, q.js, subject, payload, toolEventMessageID(envelope.CallUUID, envelope.Kind))
}

func (q *Queue) ConsumeToolEvents(ctx context.Context, logger *slog.Logger, handle func(context.Context, db.HarnessToolEvent) codesessions.HarnessToolEventDecision) {
	if q == nil || q.toolEvents == nil || handle == nil {
		return
	}
	consumePullPool(ctx, q.toolEvents, toolEventConcurrency, toolEventFetchWait, logging.LoggerOrDefault(logger), "harness tool event fetch failed", func(ctx context.Context, logger *slog.Logger, message jetstream.Msg) {
		processToolEventMessage(ctx, logger, message, handle)
	})
}

func consumePullPool(ctx context.Context, consumer jetstream.Consumer, concurrency int, fetchWait time.Duration, logger *slog.Logger, fetchFailMsg string, process func(context.Context, *slog.Logger, jetstream.Msg)) {
	slots := make(chan struct{}, concurrency)
	var workers sync.WaitGroup
	defer workers.Wait()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		message, err := fetchConsumer(ctx, consumer, fetchWait)
		if message == nil {
			<-slots
			if err == nil || ctx.Err() != nil {
				continue
			}
			logger.WarnContext(ctx, fetchFailMsg, "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		workers.Go(func() {
			defer func() { <-slots }()
			process(ctx, logger, message)
		})
	}
}

func settleToolMessage(ctx context.Context, logger *slog.Logger, message jetstream.Msg, decision codesessions.HarnessToolEventDecision, ackFailMsg, nakFailMsg string, attrs ...any) {
	if !decision.Retry {
		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toolEventAckTimeout)
		defer cancel()
		if ackErr := message.DoubleAck(ackCtx); ackErr != nil {
			logger.WarnContext(ctx, ackFailMsg, append(attrs, "error", ackErr)...)
		}
		return
	}
	delay := toolEventRetryDelay(message, decision.Delay)
	if nakErr := message.NakWithDelay(delay); nakErr != nil {
		logger.WarnContext(ctx, nakFailMsg, append(attrs, "error", nakErr)...)
	}
}

func processToolEventMessage(ctx context.Context, logger *slog.Logger, message jetstream.Msg, handle func(context.Context, db.HarnessToolEvent) codesessions.HarnessToolEventDecision) {
	envelope, err := decodeToolEvent(message.Data())
	if err != nil {
		logger.WarnContext(ctx, "invalid harness tool event dropped", "subject", message.Subject(), "error", err)
		if termErr := message.Term(); termErr != nil {
			logger.WarnContext(ctx, "terminate invalid harness tool event failed", "error", termErr)
		}
		return
	}
	decision := handle(ctx, envelope.event())
	settleToolMessage(ctx, logger, message, decision, "ack harness tool event failed", "nak harness tool event failed",
		"session_uuid", envelope.SessionUUID,
		"thread_uuid", envelope.ThreadUUID,
		"call_uuid", envelope.CallUUID,
		"tool_uuid", envelope.ToolUUID,
	)
}

func toolEventRetryDelay(message jetstream.Msg, base time.Duration) time.Duration {
	if base <= 0 {
		base = toolEventDefaultRetryDelay
	}
	meta, err := message.Metadata()
	if err != nil || meta.NumDelivered <= 3 {
		return min(base, toolEventMaxRetryDelay)
	}
	factor := min(meta.NumDelivered-2, 4)
	return min(base*time.Duration(factor), toolEventMaxRetryDelay)
}
