package sessions

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

func (h *Handler) loadStreamReplay(ctx context.Context, workspaceUUID, sessionID string, connection *streamConnection, cursorID string) ([]sessionStreamEvent, int64, error) {
	if cursorID == "" {
		return nil, 0, nil
	}
	cursor, err := h.db.GetSessionEvent(ctx, workspaceUUID, sessionID, cursorID)
	if errors.Is(err, db.ErrNotFound) {
		return nil, 0, invalidRequest(db.ErrInvalidCursor)
	}
	if err != nil {
		return nil, 0, internalError("Could not load stream cursor", err)
	}
	if !maevents.IsPublicSessionHistoryEvent(cursor.EventType) || !connection.matches(sessionStreamEventFrom(cursor)) {
		return nil, 0, invalidRequest(db.ErrInvalidCursor)
	}
	params := db.ListSessionEventsPageParams{
		WorkspaceUUID: workspaceUUID, SessionExternalID: sessionID,
		ThreadExternalID: connection.threadID, Limit: 1000, Order: "asc",
		UseEventWriteOrder: connection.cloudHarness, ExcludePending: !connection.cloudHarness,
		Cursor: &db.SessionEventPageCursor{ExternalID: cursorID, ID: cursor.WriteID},
	}
	var replay []sessionStreamEvent
	for {
		records, more, err := h.eventPayloads.ListSessionEventsPage(ctx, params)
		if err != nil {
			return nil, 0, internalError("Could not replay session events", err)
		}
		hidden, err := h.primaryOrphanToolUseIDsWithChildCopies(ctx, sessionID, connection.threadID, records)
		if err != nil {
			return nil, 0, internalError("Could not replay session events", err)
		}
		for _, record := range records {
			if maevents.IsPublicSessionHistoryEvent(record.EventType) && !primaryToolProjectionHidden(record, hidden) {
				replay = append(replay, sessionStreamEventFrom(record))
			}
		}
		if !more || len(records) == 0 {
			return replay, cursor.ThreadSeq, nil
		}
		last := records[len(records)-1]
		params.Cursor = &db.SessionEventPageCursor{ExternalID: last.ExternalID, ID: last.WriteID}
	}
}

func (h *Handler) loadStreamCatchUp(ctx context.Context, workspaceUUID, sessionID string, connection *streamConnection, cursorID string, subscribedAt time.Time) ([]sessionStreamEvent, error) {
	if cursorID != "" {
		replay, _, err := h.loadStreamReplay(ctx, workspaceUUID, sessionID, connection, cursorID)
		return replay, err
	}
	if h.eventPayloads == nil {
		return nil, nil
	}
	params := db.ListSessionEventsPageParams{
		WorkspaceUUID: workspaceUUID, SessionExternalID: sessionID,
		ThreadExternalID: connection.threadID, Limit: 1000, Order: "asc",
		UseEventWriteOrder: connection.cloudHarness, ExcludePending: !connection.cloudHarness,
	}
	var replay []sessionStreamEvent
	for {
		records, more, err := h.eventPayloads.ListSessionEventsPage(ctx, params)
		if err != nil {
			return nil, internalError("Could not catch up session events", err)
		}
		hidden, err := h.primaryOrphanToolUseIDsWithChildCopies(ctx, sessionID, connection.threadID, records)
		if err != nil {
			return nil, internalError("Could not catch up session events", err)
		}
		for _, record := range records {
			if !subscribedAt.IsZero() && !record.CreatedAt.IsZero() && record.CreatedAt.Before(subscribedAt) {
				continue
			}
			if maevents.IsPublicSessionHistoryEvent(record.EventType) && !primaryToolProjectionHidden(record, hidden) {
				replay = append(replay, sessionStreamEventFrom(record))
			}
		}
		if !more || len(records) == 0 {
			return replay, nil
		}
		last := records[len(records)-1]
		params.Cursor = &db.SessionEventPageCursor{ExternalID: last.ExternalID, ID: last.WriteID}
	}
}

func (c *streamConnection) rememberReplay(cursorID string, replay []sessionStreamEvent) {
	if cursorID == "" {
		return
	}
	if c.replayedEventIDs == nil {
		c.replayedEventIDs = make(map[string]bool, len(replay)+1)
	}
	if _, exists := c.replayedEventIDs[cursorID]; !exists {
		c.replayedEventIDs[cursorID] = false
	}
	for _, event := range replay {
		if event.ProcessedAt.IsZero() {
			if _, exists := c.replayedEventIDs[event.ExternalID]; !exists {
				c.replayedEventIDs[event.ExternalID] = false
			}
		} else {
			c.replayedEventIDs[event.ExternalID] = true
		}
	}
}
