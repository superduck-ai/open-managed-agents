package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	sandboxProvisionVersion            = 1
	sandboxProvisionFetchWait          = 2 * time.Second
	defaultSandboxProvisionConcurrency = 16
	sandboxProvisionRetryDelay         = time.Second
)

type sandboxProvisionEnvelope struct {
	Version          int       `json:"version"`
	OrganizationUUID string    `json:"organization_uuid"`
	WorkspaceUUID    string    `json:"workspace_uuid"`
	SessionUUID      string    `json:"session_uuid"`
	CodeSessionUUID  string    `json:"code_session_uuid"`
	Generation       int64     `json:"generation"`
	Attempt          int       `json:"attempt"`
	IssuedAt         time.Time `json:"issued_at"`
}

func sandboxProvisionMessageID(codeSessionUUID string, generation int64, attempt int) string {
	return fmt.Sprintf("sandbox_provision:%s:%d:%d", codeSessionUUID, generation, attempt)
}

func (e sandboxProvisionEnvelope) validate() error {
	if e.Version != sandboxProvisionVersion {
		return fmt.Errorf("unsupported harness sandbox provision version %d", e.Version)
	}
	for _, id := range []string{e.OrganizationUUID, e.WorkspaceUUID, e.SessionUUID, e.CodeSessionUUID} {
		if !canonicalUUID(id) {
			return errors.New("invalid harness sandbox provision scope")
		}
	}
	if e.Generation <= 0 || e.Attempt < 0 {
		return errors.New("invalid harness sandbox provision generation or attempt")
	}
	return nil
}

func (e sandboxProvisionEnvelope) provision() db.HarnessSandboxProvision {
	return db.HarnessSandboxProvision{
		OrganizationUUID: e.OrganizationUUID,
		WorkspaceUUID:    e.WorkspaceUUID,
		SessionUUID:      e.SessionUUID,
		CodeSessionUUID:  e.CodeSessionUUID,
		Generation:       e.Generation,
		Attempt:          e.Attempt,
	}
}

func decodeSandboxProvision(data []byte) (sandboxProvisionEnvelope, error) {
	var envelope sandboxProvisionEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return sandboxProvisionEnvelope{}, errors.New("invalid harness sandbox provision message")
	}
	return envelope, envelope.validate()
}

func (q *Queue) PublishSandboxProvision(ctx context.Context, provision db.HarnessSandboxProvision) error {
	if q == nil || q.js == nil {
		return nil
	}
	envelope := sandboxProvisionEnvelope{
		Version:          sandboxProvisionVersion,
		OrganizationUUID: provision.OrganizationUUID,
		WorkspaceUUID:    provision.WorkspaceUUID,
		SessionUUID:      provision.SessionUUID,
		CodeSessionUUID:  provision.CodeSessionUUID,
		Generation:       provision.Generation,
		Attempt:          provision.Attempt,
		IssuedAt:         time.Now().UTC().Truncate(time.Microsecond),
	}
	if err := envelope.validate(); err != nil {
		return err
	}
	payload, err := marshalJSONPayload(envelope)
	if err != nil {
		return err
	}
	subject := sandboxProvisionSubject(envelope.SessionUUID, envelope.CodeSessionUUID)
	msgID := sandboxProvisionMessageID(envelope.CodeSessionUUID, envelope.Generation, envelope.Attempt)
	return publishWithDedup(ctx, q.js, subject, payload, msgID)
}

func (q *Queue) ConsumeSandboxProvisions(
	ctx context.Context,
	concurrency int,
	logger *slog.Logger,
	handle func(context.Context, db.HarnessSandboxProvision, func()),
) {
	if q == nil || q.sandboxProvision == nil || handle == nil {
		return
	}
	if concurrency <= 0 {
		concurrency = defaultSandboxProvisionConcurrency
	}
	consumePullPool(ctx, q.sandboxProvision, concurrency, sandboxProvisionFetchWait, logging.LoggerOrDefault(logger), "harness sandbox provision fetch failed", func(ctx context.Context, logger *slog.Logger, message jetstream.Msg) {
		processSandboxProvisionMessage(ctx, logger, message, handle)
	})
}

func processSandboxProvisionMessage(
	ctx context.Context,
	logger *slog.Logger,
	message jetstream.Msg,
	handle func(context.Context, db.HarnessSandboxProvision, func()),
) {
	envelope, err := decodeSandboxProvision(message.Data())
	if err != nil {
		logger.WarnContext(ctx, "invalid harness sandbox provision dropped", "subject", message.Subject(), "error", err)
		if termErr := message.Term(); termErr != nil {
			logger.WarnContext(ctx, "terminate invalid harness sandbox provision failed", "error", termErr)
		}
		return
	}
	attrs := []any{
		"session_uuid", envelope.SessionUUID,
		"code_session_uuid", envelope.CodeSessionUUID,
		"generation", envelope.Generation,
		"attempt", envelope.Attempt,
	}
	runAckNowMessage(ctx, logger, message, "ack harness sandbox provision failed", "nak harness sandbox provision failed", attrs, func(ackNow func()) codesessions.HarnessToolEventDecision {
		handle(ctx, envelope.provision(), ackNow)
		return codesessions.HarnessToolEventDecision{Retry: true, Delay: sandboxProvisionRetryDelay}
	})
}
