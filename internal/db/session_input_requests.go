package db

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"

	"github.com/superduck-ai/yourbatis"
)

var ErrSessionInputRequestConflict = errors.New("session input request key already used with different events")

type SessionInputRequest struct {
	Key         string
	Fingerprint string
}

type PendingSessionInputRequest struct {
	Session Session
	Request SessionInputRequest
	Changes SessionEventChanges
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

func (d *DB) ListPendingSessionInputRequests(ctx context.Context, cutoff time.Time, limit int) ([]PendingSessionInputRequest, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := NewSessionInputRequestMapper(d.mapperDB).ListPendingHandoffs(ctx, cutoff, limit)
	if err != nil {
		return nil, err
	}
	eventMapper := NewSessionEventMapper(d.mapperDB)
	pending := make([]PendingSessionInputRequest, 0, len(rows))
	for _, row := range rows {
		session := Session{
			UUID:             row.SessionUUID,
			ExternalID:       row.SessionExternalID,
			OrganizationUUID: row.OrganizationUUID,
			WorkspaceUUID:    row.WorkspaceUUID,
		}
		changes, err := loadSessionInputRequestChanges(ctx, eventMapper, session, row.EventIDs, row.SettledInputEventIDs, false)
		if err != nil {
			if errors.Is(mapNoRows(err), ErrNotFound) {
				continue
			}
			return nil, err
		}
		pending = append(pending, PendingSessionInputRequest{
			Session: session,
			Request: SessionInputRequest{Key: row.RequestKey, Fingerprint: row.Fingerprint},
			Changes: changes,
		})
	}
	return pending, nil
}

func (d *DB) ListPendingWorkerInputEvents(ctx context.Context, cutoff time.Time, limit int) ([]SessionEvent, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := NewSessionEventMapper(d.mapperDB).ListPendingWorkerInputs(ctx, cutoff, limit)
	if err != nil {
		return nil, err
	}
	return sessionEventsFromRows(rows), nil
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
	for _, id := range eventIDs {
		event, err := mapper.FindByExternalID(ctx, session.WorkspaceUUID, session.ExternalID, id)
		if err != nil {
			return SessionEventChanges{}, err
		}
		changes.Events = append(changes.Events, event.event())
	}
	changes.Replayed = true
	changes.InputHandoffCompleted = handoffCompleted
	return changes, nil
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
	return NewSessionInputRequestMapper(executor).Insert(ctx, session, request, sessionInputRequestRow{EventIDs: string(events), SettledInputEventIDs: string(settled)})
}
