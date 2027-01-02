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
	return h.publishCodeSessionEvents(ctx, route, payloads, nil, nil)
}

func (h *Handler) PublishCodeSessionEventsForEpoch(ctx context.Context, codeSession db.CodeSession, workerEpoch int64, payloads []json.RawMessage) error {
	route := codesessions.CodeSessionStreamRoute{CodeSessionID: codeSession.ExternalID, WorkspaceUUID: codeSession.WorkspaceUUID, SessionExternalID: codeSession.SessionExternalID}
	fence := &db.SessionWorkerEpochFence{CodeSessionExternalID: codeSession.ExternalID, WorkerEpoch: workerEpoch}
	return h.publishCodeSessionEvents(ctx, route, payloads, nil, fence)
}

func (h *Handler) PublishBrainClaimFailure(ctx context.Context, claim db.CodeSessionClaim, payloads []json.RawMessage) error {
	route := codesessions.CodeSessionStreamRoute{CodeSessionID: claim.CodeSessionExternalID, WorkspaceUUID: claim.WorkspaceUUID, SessionExternalID: claim.SessionExternalID}
	return h.publishCodeSessionEvents(ctx, route, payloads, &claim, nil)
}

func (h *Handler) publishCodeSessionEvents(ctx context.Context, route codesessions.CodeSessionStreamRoute, payloads []json.RawMessage, claim *db.CodeSessionClaim, fence *db.SessionWorkerEpochFence) error {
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
	stagedThreads := newStagedSessionThreads()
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
		batch, err := h.sessionEventsFromCodeSessionPayload(ctx, session, route.CodeSessionID, raw, now, stagedThreads)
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
	changes, err := h.appendCodeSessionEvents(ctx, session, stagedThreads.ordered, events, claim, fence)
	if err != nil {
		if errors.Is(err, db.ErrInvalidState) && !hasModelRequest {
			return nil
		}
		return err
	}
	h.codeSessions.PurgeWorkerEvents(ctx, changes.RetiredCodeSessionIDs)
	if changes.SessionTerminated || len(changes.RetiredCodeSessionIDs) > 0 {
		h.enqueueSessionSandboxReclaims(ctx, session)
	}
	h.publishSessionEvents(ctx, changes.Events)
	h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, changes.Events)
	return h.enforceBudgetAfterEvents(ctx, session.WorkspaceUUID, session.ExternalID, events)
}

func (h *Handler) appendCodeSessionEvents(ctx context.Context, session db.Session, stagedThreads []db.SessionThread, events []db.SessionEvent, claim *db.CodeSessionClaim, fence *db.SessionWorkerEpochFence) (db.SessionEventChanges, error) {
	if h.appendCodeEvents != nil {
		return h.appendCodeEvents(ctx, session, events, claim)
	}
	if claim != nil {
		return h.eventPayloads.AppendBrainClaimFailure(ctx, *claim, events)
	}
	if fence != nil {
		return h.eventPayloads.AppendSessionEventsIfAbsentForEpoch(ctx, session.WorkspaceUUID, session.ExternalID, *fence, stagedThreads, events)
	}
	if len(stagedThreads) > 0 {
		return h.eventPayloads.AppendSessionEventsIfAbsentWithThreads(ctx, session.WorkspaceUUID, session.ExternalID, stagedThreads, events)
	}
	return h.eventPayloads.AppendSessionEventsIfAbsent(ctx, session.WorkspaceUUID, session.ExternalID, events)
}
