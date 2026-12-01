package db

import (
	"context"

	"github.com/superduck-ai/yourbatis"
)

type ManagedAgentActivationTx struct {
	codeSessionMapper  CodeSessionMapper
	sessionMapper      SessionMapper
	sessionEventMapper SessionEventMapper
	harnessTurnMapper  HarnessTurnMapper
}

func (d *DB) WithManagedAgentActivationTx(
	ctx context.Context,
	fn func(ManagedAgentActivationTx) error,
) error {
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		return fn(ManagedAgentActivationTx{
			codeSessionMapper:  NewCodeSessionMapper(executor),
			sessionMapper:      NewSessionMapper(executor),
			sessionEventMapper: NewSessionEventMapper(executor),
			harnessTurnMapper:  NewHarnessTurnMapper(executor),
		})
	})
}

func (tx ManagedAgentActivationTx) ListDispatchableHarnessTurns(ctx context.Context, session Session) ([]HarnessTurn, error) {
	ref := harnessTurnRef(session, "")
	rows, err := tx.harnessTurnMapper.ListDispatchableForSession(ctx, ref)
	return decodeHarnessSessionTurns(ref, rows, err)
}

func (tx ManagedAgentActivationTx) MarkHarnessTurnPublished(ctx context.Context, ref HarnessTurnRef) error {
	return tx.harnessTurnMapper.MarkPublished(ctx, ref.normalized())
}

// WithLockedActiveCodeSession serializes direct JetStream publication with
// other Code Session lifecycle changes. The callback runs while the row lock is
// held, so termination cannot purge the subject between the status check and
// PubAck. A completed tool request is cleared before releasing the same lock,
// so a worker running report cannot observe the old pending request.
func (d *DB) WithLockedActiveCodeSession(
	ctx context.Context,
	codeSessionExternalID string,
	completedToolID string,
	workerTraceParent *string,
	fn func(CodeSession) error,
) error {
	return d.withLockedCodeSession(ctx, codeSessionExternalID, func(executor yourbatis.Executor, row codeSessionRow) error {
		if row.Status != "active" {
			return ErrInvalidState
		}
		if err := fn(row.session()); err != nil {
			return err
		}
		if completedToolID != "" {
			if err := NewCodeSessionMapper(executor).ClearToolPermissionRequest(ctx, row.WorkspaceUUID, row.ExternalID, completedToolID); err != nil {
				return err
			}
		}
		if workerTraceParent != nil {
			return requestCodeSessionWorker(ctx, executor, row.OrganizationUUID, row.WorkspaceUUID, row.ExternalID, *workerTraceParent)
		}
		return nil
	})
}

// ListSessionEventsForActivation returns complete public history in insertion order.
func (tx ManagedAgentActivationTx) ListSessionEventsForActivation(
	ctx context.Context,
	session Session,
) ([]SessionEvent, error) {
	rows, err := tx.sessionEventMapper.ListSessionEventsForActivation(
		ctx,
		session.OrganizationUUID,
		session.WorkspaceUUID,
		session.UUID,
	)
	if err != nil {
		return nil, err
	}
	events := make([]SessionEvent, len(rows))
	for i, row := range rows {
		events[i] = row.event()
	}
	return events, nil
}
