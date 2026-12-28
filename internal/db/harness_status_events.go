package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/yourbatis"
)

type HarnessRecoveredSessionEvents struct {
	WorkspaceUUID     string
	SessionExternalID string
	Events            []SessionEvent
}

func emitHarnessThreadStatusTx(ctx context.Context, executor yourbatis.Executor, session Session, threadUUID, eventType, idempotencyKey string) ([]SessionEvent, error) {
	threadMapper := NewSessionThreadMapper(executor)
	primaryRow, err := threadMapper.FindEventPrimary(ctx, session.WorkspaceUUID, session.UUID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	targetExternalID := primaryRow.ExternalID
	if threadUUID != "" && threadUUID != session.UUID && threadUUID != primaryRow.UUID {
		subRow, err := threadMapper.FindByUUID(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, threadUUID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return nil, err
		}
		targetExternalID = subRow.ExternalID
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	event := SessionEvent{
		UUID:             uuid.NewString(),
		ExternalID:       derivedStatusEventID(idempotencyKey, eventType),
		EventType:        eventType,
		StatusThreadID:   targetExternalID,
		ThreadExternalID: &targetExternalID,
		CreatedAt:        now,
		ProcessedAt:      now,
	}
	res, err := insertSessionHistoryTx(ctx, executor, &session, []SessionEvent{event}, nil)
	if err != nil {
		return nil, err
	}
	return res.Events, nil
}
