package db

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"time"
	"uuid"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

var ErrSessionInputRequestConflict = errors.New("session input request key already used with different events")

type SessionInputRequest struct {
	Key         string
	Fingerprint string
}

type PendingSessionInputRequest struct {
	ID            int64
	Session       Session
	Request       SessionInputRequest
	Changes       SessionEventChanges
	AttemptCount  int
	MissingEvents bool
}

func (d *DB) FindSessionInputRequest(ctx context.Context, session Session, request SessionInputRequest) (SessionEventChanges, bool, error) {
	return findSessionInputRequest(ctx, d.mapperDB, session, request)
}

func (d *DB) CompleteSessionInputRequestHandoff(ctx context.Context, session Session, request SessionInputRequest) error {
	rows, err := NewSessionInputRequestMapper(d.mapperDB).CompleteHandoff(ctx, session, request)
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) CompleteSessionInputRequestHandoffByID(ctx context.Context, id int64) error {
	_, err := NewSessionInputRequestMapper(d.mapperDB).CompleteHandoffByID(ctx, id)
	return err
}

func (d *DB) RecordSessionInputHandoffFailure(ctx context.Context, id int64, nextAttemptAt time.Time) error {
	return NewSessionInputRequestMapper(d.mapperDB).RecordHandoffFailure(ctx, id, nextAttemptAt)
}

func (d *DB) CompleteSessionInputRequestsCoveredByEvents(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string, eventIDs []string) error {
	if len(eventIDs) == 0 {
		return nil
	}
	encoded, err := json.Marshal(eventIDs)
	if err != nil {
		return err
	}
	return NewSessionInputRequestMapper(d.mapperDB).CompletePendingCoveredByEvents(ctx, organizationUUID, workspaceUUID, sessionUUID, string(encoded))
}

func (d *DB) ClaimPendingSessionInputRequests(ctx context.Context, now, graceCutoff, claimUntil time.Time, limit int) ([]PendingSessionInputRequest, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := NewSessionInputRequestMapper(d.mapperDB).ClaimPendingHandoffs(ctx, now, graceCutoff, claimUntil, limit)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b pendingSessionInputRequestRow) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	eventMapper := NewSessionEventMapper(d.mapperDB)
	pending := make([]PendingSessionInputRequest, 0, len(rows))
	for _, row := range rows {
		session := Session{
			UUID:             row.SessionUUID,
			ExternalID:       row.SessionExternalID,
			OrganizationUUID: row.OrganizationUUID,
			WorkspaceUUID:    row.WorkspaceUUID,
		}
		changes, missing, err := loadPendingReplayChanges(ctx, eventMapper, session, row.EventIDs, row.SettledInputEventIDs)
		if err != nil {
			return nil, err
		}
		pending = append(pending, PendingSessionInputRequest{
			ID:            row.ID,
			Session:       session,
			Request:       SessionInputRequest{Key: row.RequestKey, Fingerprint: row.Fingerprint},
			Changes:       changes,
			AttemptCount:  row.AttemptCount,
			MissingEvents: missing,
		})
	}
	return pending, nil
}

func findSessionInputRequest(ctx context.Context, executor yourbatis.Executor, session Session, request SessionInputRequest) (SessionEventChanges, bool, error) {
	row, found, err := NewSessionInputRequestMapper(executor).Find(ctx, session, request)
	if err != nil || !found {
		return SessionEventChanges{}, false, err
	}
	if row.Fingerprint != request.Fingerprint {
		return SessionEventChanges{}, false, ErrSessionInputRequestConflict
	}
	changes, err := loadSessionInputRequestChanges(ctx, NewSessionEventMapper(executor), session, row.EventIDs, row.SettledInputEventIDs, row.HandoffCompleted)
	if err != nil {
		return SessionEventChanges{}, false, err
	}
	reqCopy := request
	changes.HandoffRequest = &reqCopy
	return changes, true, nil
}

func loadSessionInputRequestChanges(ctx context.Context, mapper SessionEventMapper, session Session, rawEventIDs, rawSettledIDs string, handoffCompleted bool) (SessionEventChanges, error) {
	var eventIDs []string
	var changes SessionEventChanges
	if err := json.Unmarshal([]byte(rawEventIDs), &eventIDs); err != nil {
		return SessionEventChanges{}, err
	}
	if err := json.Unmarshal([]byte(rawSettledIDs), &changes.SettledInputEventIDs); err != nil {
		return SessionEventChanges{}, err
	}
	if len(eventIDs) > 0 {
		rows, err := mapper.FindByExternalIDs(ctx, session.WorkspaceUUID, session.ExternalID, eventIDs)
		if err != nil {
			return SessionEventChanges{}, err
		}
		byID := make(map[string]SessionEvent, len(rows))
		for _, row := range rows {
			byID[row.ExternalID] = row.event()
		}
		changes.Events = make([]SessionEvent, 0, len(eventIDs))
		for _, id := range eventIDs {
			event, ok := byID[id]
			if !ok {
				return SessionEventChanges{}, ErrNotFound
			}
			changes.Events = append(changes.Events, event)
		}
	}
	changes.Replayed = true
	changes.InputHandoffCompleted = handoffCompleted
	return changes, nil
}

func loadPendingReplayChanges(ctx context.Context, mapper SessionEventMapper, session Session, rawEventIDs, rawSettledIDs string) (SessionEventChanges, bool, error) {
	var eventIDs []string
	var changes SessionEventChanges
	if err := json.Unmarshal([]byte(rawEventIDs), &eventIDs); err != nil {
		return SessionEventChanges{}, false, err
	}
	if err := json.Unmarshal([]byte(rawSettledIDs), &changes.SettledInputEventIDs); err != nil {
		return SessionEventChanges{}, false, err
	}
	missing := false
	if len(eventIDs) > 0 {
		rows, err := mapper.FindPendingReplayEventsByExternalIDs(ctx, session.WorkspaceUUID, session.ExternalID, eventIDs)
		if err != nil {
			return SessionEventChanges{}, false, err
		}
		byID := make(map[string]SessionEvent, len(rows))
		for _, row := range rows {
			byID[row.ExternalID] = row.event()
		}
		changes.Events = make([]SessionEvent, 0, len(eventIDs))
		for _, id := range eventIDs {
			event, ok := byID[id]
			if !ok {
				missing = true
				continue
			}
			changes.Events = append(changes.Events, event)
		}
	}
	changes.Replayed = true
	changes.InputHandoffCompleted = false
	return changes, missing, nil
}

func hasWorkerInputEvents(changes SessionEventChanges) bool {
	return slices.ContainsFunc(changes.WorkerInputEvents(), func(event SessionEvent) bool {
		return maevents.IsPublicWorkerInputEvent(event.EventType)
	})
}

func internalAutoHandoffRequest() SessionInputRequest {
	return SessionInputRequest{
		Key:         "_internal_handoff:" + uuid.NewV4().String() + ":" + uuid.NewV4().String() + ":" + uuid.NewV4().String() + ":" + uuid.NewV4().String(),
		Fingerprint: "_internal_handoff",
	}
}

func saveSessionInputRequest(ctx context.Context, executor yourbatis.Executor, session Session, request SessionInputRequest, changes SessionEventChanges) error {
	ids := make([]string, 0, len(changes.Events))
	for _, event := range changes.Events {
		ids = append(ids, event.ExternalID)
	}
	events, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	settled, err := json.Marshal(changes.SettledInputEventIDs)
	if err != nil {
		return err
	}
	return NewSessionInputRequestMapper(executor).Insert(ctx, session, request, sessionInputRequestRow{
		EventIDs:             string(events),
		SettledInputEventIDs: string(settled),
		HandoffCompleted:     !hasWorkerInputEvents(changes),
	})
}
