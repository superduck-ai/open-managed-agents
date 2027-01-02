package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func sessionInputRequest(key string, events []byte) (*db.SessionInputRequest, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	if len(key) > 128 {
		return nil, errors.New("Idempotency-Key must contain at most 128 bytes")
	}
	canonical := jsontext.Value(events).Clone()
	if err := canonical.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)); err != nil {
		return nil, err
	}
	return new(db.SessionInputRequest{Key: key, Fingerprint: fmt.Sprintf("%x", sha256.Sum256(canonical))}), nil
}

func (h *Handler) deliverSessionInputChanges(w http.ResponseWriter, r *http.Request, session db.Session, changes db.SessionEventChanges, request *db.SessionInputRequest) error {
	ctx, cancel := sessionInputHandoffContext(r.Context())
	defer cancel()
	if !changes.Replayed {
		h.codeSessions.PurgeWorkerEvents(ctx, changes.RetiredCodeSessionIDs)
		if changes.SessionTerminated || len(changes.RetiredCodeSessionIDs) > 0 {
			h.enqueueSessionSandboxReclaims(ctx, session)
		}
		recordAcceptedSessionEvents(ctx, changes.Events)
		h.publishSessionEvents(ctx, changes.Events)
		h.enqueueWebhooksForSessionEvents(ctx, session.WorkspaceUUID, session.ExternalID, changes.Events)
	}
	if !changes.InputHandoffCompleted {
		if err := h.codeSessions.QueueSessionInputChanges(ctx, session, changes); err != nil {
			h.logger.ErrorContext(ctx, "queue session events for code session", "session_id", session.ExternalID, "error", err)
			recordSessionHandoffFailure(ctx, err)
			return queueCodeSessionEventsError(err)
		}
		handoffRequest := request
		if handoffRequest == nil {
			handoffRequest = changes.HandoffRequest
		}
		if handoffRequest != nil {
			if err := h.db.CompleteSessionInputRequestHandoff(ctx, session, *handoffRequest); err != nil {
				return mapSessionLoadError(err, session.ExternalID)
			}
		}
	}
	data := make([]json.RawMessage, 0, len(changes.Events))
	for _, event := range changes.Events {
		if allowedPublicEventType(event.EventType) {
			data = append(data, sessionEventPayload(event))
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, sendEventsResponse{Data: data})
	return nil
}

func sessionInputHandoffContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}
