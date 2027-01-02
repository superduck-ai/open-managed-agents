package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

func (h *Handler) ProcessCodeSessionInputs(ctx context.Context, codeSession db.CodeSession, epoch int64, inputIDs []string) error {
	events, err := h.db.ProcessSessionInputsForWorker(ctx, codeSession, epoch, inputIDs)
	if err != nil {
		return err
	}
	recordSessionInputQueueWait(ctx, events)
	events, err = h.eventPayloads.RestorePublicPage(ctx, events)
	if err != nil {
		return err
	}
	h.publishSessionEvents(ctx, events)
	h.enqueueWebhooksForSessionEvents(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID, events)
	return nil
}

func (h *Handler) PublishCodeSessionEvents(ctx context.Context, codeSession db.CodeSession, payloads []json.RawMessage) error {
	route := codesessions.CodeSessionStreamRoute{CodeSessionID: codeSession.ExternalID, WorkspaceUUID: codeSession.WorkspaceUUID, SessionExternalID: codeSession.SessionExternalID}
	return h.publishCodeSessionEvents(ctx, route, payloads, nil)
}

func (h *Handler) PublishBrainClaimFailure(ctx context.Context, claim db.CodeSessionClaim, payloads []json.RawMessage) error {
	route := codesessions.CodeSessionStreamRoute{CodeSessionID: claim.CodeSessionExternalID, WorkspaceUUID: claim.WorkspaceUUID, SessionExternalID: claim.SessionExternalID}
	return h.publishCodeSessionEvents(ctx, route, payloads, &claim)
}

func (h *Handler) ReconcileRunningCodeSession(ctx context.Context, codeSession db.CodeSession, payload json.RawMessage) error {
	if h == nil || len(payload) == 0 {
		return nil
	}
	session, found, err := h.budgetStoreOrDefault().GetSessionCore(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	events, err := h.sessionEventsFromCodeSessionPayload(ctx, session, codeSession.ExternalID, payload, time.Now().UTC())
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}
	changes, err := h.db.ReconcileRunningSessionAfterToolClear(ctx, codeSession, events[0])
	if err != nil {
		if errors.Is(err, db.ErrInvalidState) {
			return nil
		}
		return err
	}
	if len(changes.Events) == 0 {
		return nil
	}
	h.publishSessionEvents(ctx, changes.Events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, changes.Events)
	return nil
}

func (h *Handler) publishCodeSessionEvents(ctx context.Context, route codesessions.CodeSessionStreamRoute, payloads []json.RawMessage, claim *db.CodeSessionClaim) error {
	if h == nil || len(payloads) == 0 {
		return nil
	}
	session, found, err := h.budgetStoreOrDefault().GetSessionCore(ctx, route.WorkspaceUUID, route.SessionExternalID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	var streamEvents []db.SessionEvent
	var events []db.SessionEvent
	var hasModelRequest bool
	now := time.Now().UTC()
	for _, raw := range payloads {
		eventType := rawSessionEventType(raw)
		isModelRequest := eventType == "span.model_request_start" || eventType == "span.model_request_end"
		hasModelRequest = hasModelRequest || isModelRequest
		if maevents.IsStreamDelta(eventType) {
			if maevents.IsThinkingDelta(raw) {
				continue
			}
			event, err := h.streamDeltaEventFromCodeSessionPayload(ctx, session, route.CodeSessionID, raw, now)
			if err != nil {
				h.logger.WarnContext(ctx, "skip code session stream delta", "session_id", session.ExternalID, "code_session_id", route.CodeSessionID, "error", err)
				continue
			}
			streamEvents = append(streamEvents, event)
			continue
		}
		batch, err := h.sessionEventsFromCodeSessionPayload(ctx, session, route.CodeSessionID, raw, now)
		if err != nil {
			if maevents.IsPersistedManagedAgentEvent(eventType) {
				return err
			}
			h.logger.WarnContext(ctx, "skip code session event", "session_id", session.ExternalID, "code_session_id", route.CodeSessionID, "error", err)
			continue
		}
		events = append(events, batch...)
	}
	h.publishSessionEvents(ctx, streamEvents)
	if len(events) == 0 {
		return nil
	}
	changes, err := h.appendCodeSessionEvents(ctx, session, events, claim)
	if err != nil {
		if errors.Is(err, db.ErrInvalidState) && !hasModelRequest {
			return nil
		}
		return err
	}
	h.codeSessions.PurgeWorkerEvents(ctx, changes.RetiredCodeSessionIDs)
	h.publishSessionEvents(ctx, changes.Events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, changes.Events)
	return h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
}

func (h *Handler) appendCodeSessionEvents(ctx context.Context, session db.Session, events []db.SessionEvent, claim *db.CodeSessionClaim) (db.SessionEventChanges, error) {
	if h.appendCodeEvents != nil {
		return h.appendCodeEvents(ctx, session, events, claim)
	}
	if claim != nil {
		return h.eventPayloads.AppendBrainClaimFailure(ctx, *claim, events)
	}
	return h.eventPayloads.AppendSessionEventsIfAbsent(ctx, session.WorkspaceUUID, session.ExternalID, events)
}
