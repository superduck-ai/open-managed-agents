package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	toolExecuteVersion                   = 1
	toolExecuteFetchWait                 = 2 * time.Second
	toolExecuteConcurrency               = 8
	defaultSandboxToolExecuteConcurrency = 128
)

type toolExecuteEnvelope struct {
	Version          int       `json:"version"`
	Pool             string    `json:"pool"`
	OrganizationUUID string    `json:"organization_uuid"`
	WorkspaceUUID    string    `json:"workspace_uuid"`
	SessionUUID      string    `json:"session_uuid"`
	ThreadUUID       string    `json:"thread_uuid"`
	CodeSessionUUID  string    `json:"code_session_uuid"`
	TurnUUID         string    `json:"turn_uuid"`
	ToolUUID         string    `json:"tool_uuid"`
	CallID           string    `json:"call_id"`
	ToolName         string    `json:"tool_name"`
	DispatchAttempt  int       `json:"dispatch_attempt,omitempty"`
	IssuedAt         time.Time `json:"issued_at"`
}

func toolExecuteMessageID(toolUUID string, attempt int) string {
	if attempt <= 0 {
		return "tool_exec:" + toolUUID
	}
	return fmt.Sprintf("tool_exec:%s:%d", toolUUID, attempt)
}

func validToolExecutePool(pool string) bool {
	switch pool {
	case sessioncontract.HarnessToolPoolSandbox, sessioncontract.HarnessToolPoolMCP, sessioncontract.HarnessToolPoolHost:
		return true
	default:
		return false
	}
}

func (e toolExecuteEnvelope) validate() error {
	if e.Version != toolExecuteVersion {
		return fmt.Errorf("unsupported harness tool execute version %d", e.Version)
	}
	if !validToolExecutePool(e.Pool) {
		return errors.New("unsupported harness tool execute pool")
	}
	for _, id := range []string{
		e.OrganizationUUID, e.WorkspaceUUID, e.SessionUUID,
		e.ThreadUUID, e.CodeSessionUUID, e.TurnUUID, e.ToolUUID,
	} {
		if !canonicalUUID(id) {
			return errors.New("invalid harness tool execute scope")
		}
	}
	if e.ToolName == "" {
		return errors.New("missing harness tool execute name")
	}
	return nil
}

func (e toolExecuteEnvelope) execution() db.HarnessToolExecution {
	return db.HarnessToolExecution{
		Turn: db.HarnessTurnRef{
			UUID:             e.TurnUUID,
			OrganizationUUID: e.OrganizationUUID,
			WorkspaceUUID:    e.WorkspaceUUID,
			SessionUUID:      e.SessionUUID,
			ThreadUUID:       e.ThreadUUID,
		},
		CodeSessionUUID: e.CodeSessionUUID,
		ToolUUID:        e.ToolUUID,
		CallID:          e.CallID,
		ToolName:        e.ToolName,
		Pool:            e.Pool,
		DispatchAttempt: e.DispatchAttempt,
	}
}

func decodeToolExecute(data []byte) (toolExecuteEnvelope, error) {
	var envelope toolExecuteEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return toolExecuteEnvelope{}, errors.New("invalid harness tool execute message")
	}
	return envelope, envelope.validate()
}

func buildToolExecuteMessage(execution db.HarnessToolExecution) (string, []byte, toolExecuteEnvelope, error) {
	ref := execution.Turn
	envelope := toolExecuteEnvelope{
		Version:          toolExecuteVersion,
		Pool:             execution.Pool,
		OrganizationUUID: ref.OrganizationUUID,
		WorkspaceUUID:    ref.WorkspaceUUID,
		SessionUUID:      ref.SessionUUID,
		ThreadUUID:       ref.EffectiveThreadUUID(),
		CodeSessionUUID:  execution.CodeSessionUUID,
		TurnUUID:         ref.UUID,
		ToolUUID:         execution.ToolUUID,
		CallID:           execution.CallID,
		ToolName:         execution.ToolName,
		DispatchAttempt:  execution.DispatchAttempt,
		IssuedAt:         time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := envelope.validate(); err != nil {
		return "", nil, toolExecuteEnvelope{}, err
	}
	payload, err := marshalJSONPayload(envelope)
	if err != nil {
		return "", nil, toolExecuteEnvelope{}, err
	}
	return toolExecuteSubject(envelope.Pool, envelope.SessionUUID, envelope.ThreadUUID), payload, envelope, nil
}

func (q *Queue) PublishToolExecute(ctx context.Context, execution db.HarnessToolExecution) error {
	subject, payload, envelope, err := buildToolExecuteMessage(execution)
	if err != nil {
		return err
	}
	return q.publishWithDedup(ctx, ToolExecuteStreamName, subject, payload, toolExecuteMessageID(envelope.ToolUUID, envelope.DispatchAttempt))
}

func PublishDuplicateToolExecutions(ctx context.Context, conn *nats.Conn, execution db.HarnessToolExecution, copies int) error {
	if conn == nil {
		return errors.New("nats connection is required")
	}
	if copies <= 0 {
		copies = 2
	}
	subject, payload, _, err := buildToolExecuteMessage(execution)
	if err != nil {
		return err
	}
	js, err := jetstream.New(conn)
	if err != nil {
		return err
	}
	for range copies {
		if _, err := js.Publish(ctx, subject, payload); err != nil {
			return err
		}
	}
	return nil
}

func (q *Queue) ConsumeSandboxToolExecutions(ctx context.Context, concurrency int, logger *slog.Logger, handle func(context.Context, db.HarnessToolExecution) codesessions.HarnessToolEventDecision) {
	if q == nil || q.toolExecuteSandbox == nil || handle == nil {
		return
	}
	if concurrency <= 0 {
		concurrency = defaultSandboxToolExecuteConcurrency
	}
	consumePullPool(ctx, q.toolExecuteSandbox, concurrency, toolExecuteFetchWait, logging.LoggerOrDefault(logger), "harness tool execute fetch failed", func(ctx context.Context, logger *slog.Logger, message jetstream.Msg) {
		processToolExecuteMessage(ctx, logger, message, func(ctx context.Context, exec db.HarnessToolExecution, _ func()) codesessions.HarnessToolEventDecision {
			return handle(ctx, exec)
		})
	})
}

func (q *Queue) ConsumeMCPToolExecutions(ctx context.Context, concurrency int, logger *slog.Logger, handle func(context.Context, db.HarnessToolExecution, func()) codesessions.HarnessToolEventDecision) {
	if q == nil || q.toolExecuteMCP == nil || handle == nil {
		return
	}
	if concurrency <= 0 {
		concurrency = toolExecuteConcurrency
	}
	consumePullPool(ctx, q.toolExecuteMCP, concurrency, toolExecuteFetchWait, logging.LoggerOrDefault(logger), "harness mcp tool execute fetch failed", func(ctx context.Context, logger *slog.Logger, message jetstream.Msg) {
		processToolExecuteMessage(ctx, logger, message, handle)
	})
}

func decodeToolExecuteOrTerm(ctx context.Context, logger *slog.Logger, message jetstream.Msg) (toolExecuteEnvelope, bool) {
	envelope, err := decodeToolExecute(message.Data())
	if err != nil {
		logger.WarnContext(ctx, "invalid harness tool execute dropped", "subject", message.Subject(), "error", err)
		if termErr := message.Term(); termErr != nil {
			logger.WarnContext(ctx, "terminate invalid harness tool execute failed", "error", termErr)
		}
		return toolExecuteEnvelope{}, false
	}
	return envelope, true
}

func runAckNowMessage(
	ctx context.Context,
	logger *slog.Logger,
	message jetstream.Msg,
	ackFailMsg string,
	nakFailMsg string,
	attrs []any,
	invoke func(ackNow func()) codesessions.HarnessToolEventDecision,
) {
	acked := false
	ackNow := func() {
		if acked {
			return
		}
		acked = true
		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toolEventAckTimeout)
		defer cancel()
		if ackErr := message.DoubleAck(ackCtx); ackErr != nil {
			logger.WarnContext(ctx, ackFailMsg, append(attrs, "error", ackErr)...)
		}
	}
	decision := invoke(ackNow)
	if acked || ctx.Err() != nil {
		return
	}
	settleToolMessage(ctx, logger, message, decision, ackFailMsg, nakFailMsg, attrs...)
}

func processToolExecuteMessage(ctx context.Context, logger *slog.Logger, message jetstream.Msg, handle func(context.Context, db.HarnessToolExecution, func()) codesessions.HarnessToolEventDecision) {
	envelope, ok := decodeToolExecuteOrTerm(ctx, logger, message)
	if !ok {
		return
	}
	attrs := []any{
		"pool", envelope.Pool,
		"session_uuid", envelope.SessionUUID,
		"thread_uuid", envelope.ThreadUUID,
		"turn_id", envelope.TurnUUID,
		"tool_uuid", envelope.ToolUUID,
	}
	runAckNowMessage(ctx, logger, message, "ack harness tool execute failed", "nak harness tool execute failed", attrs, func(ackNow func()) codesessions.HarnessToolEventDecision {
		return handle(ctx, envelope.execution(), ackNow)
	})
}
