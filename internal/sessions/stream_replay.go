package sessions

import (
	"context"
	"errors"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

const streamReplayPageLimit = 1000

func (h *Handler) validateStreamReplayCursor(ctx context.Context, workspaceUUID, sessionID string, connection *streamConnection, cursorID string) error {
	if cursorID == "" {
		return nil
	}
	cursor, err := h.db.GetSessionEvent(ctx, workspaceUUID, sessionID, cursorID)
	if errors.Is(err, db.ErrNotFound) {
		return invalidRequest(db.ErrInvalidCursor)
	}
	if err != nil {
		return internalError("Could not load stream cursor", err)
	}
	if !maevents.IsPublicSessionHistoryEvent(cursor.EventType) || !connection.matches(sessionStreamEventFrom(cursor)) {
		return invalidRequest(db.ErrInvalidCursor)
	}
	return nil
}

func (h *Handler) loadStreamReplayPage(ctx context.Context, workspaceUUID, sessionID string, connection *streamConnection, afterEventID string) ([]sessionStreamEvent, string, bool, error) {
	params := db.ListSessionEventsPageParams{
		WorkspaceUUID: workspaceUUID, SessionExternalID: sessionID,
		ThreadExternalID: connection.threadID, Limit: streamReplayPageLimit, Order: "asc",
		Cursor: &db.SessionEventPageCursor{ExternalID: afterEventID},
	}
	records, more, err := h.eventPayloads.ListSessionEventsPage(ctx, params)
	if err != nil {
		return nil, "", false, internalError("Could not replay session events", err)
	}
	hidden, err := h.primaryOrphanToolUseIDsWithChildCopies(ctx, sessionID, connection.threadID, records)
	if err != nil {
		return nil, "", false, internalError("Could not replay session events", err)
	}
	replay := make([]sessionStreamEvent, 0, len(records))
	for _, record := range records {
		if record.EventType == "user.message" && record.ProcessedAt.IsZero() {
			continue
		}
		if maevents.IsPublicSessionHistoryEvent(record.EventType) && !primaryToolProjectionHidden(record, hidden) {
			replay = append(replay, sessionStreamEventFrom(record))
		}
	}
	if !more || len(records) == 0 {
		return replay, "", false, nil
	}
	return replay, records[len(records)-1].ExternalID, true, nil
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
		c.replayedEventIDs[event.ExternalID] = !event.ProcessedAt.IsZero()
	}
}

func (c *streamConnection) rememberReplayedEvent(cursorID string, event sessionStreamEvent) {
	if cursorID == "" {
		return
	}
	if c.replayedEventIDs == nil {
		c.replayedEventIDs = make(map[string]bool, 64)
		c.replayedEventIDs[cursorID] = false
	}
	c.replayedEventIDs[event.ExternalID] = !event.ProcessedAt.IsZero()
}
