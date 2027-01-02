package codesessions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

const (
	maxIngressBodySize          = 16 << 20
	maxLoggedWorkerRequestBytes = 256 << 10
	codeSessionWorkerLeaseTTL   = 60 * time.Second
	codeSessionWorkerLeaseGrace = 10 * time.Second
	internalEventsPageSize      = 500
	// workerEpochValidationInterval 是 SSE 流上 epoch 校验的共享节流间隔；
	// ticker 与逐消息校验都按该窗口执行，epoch 变更的可见延迟上界一致。
	workerEpochValidationInterval = time.Second
)

func (h *Handler) handlePutCodeSessionWorker(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, authorized := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !authorized {
		return
	}
	input, err := decodeCodeSessionWorkerStateBody(w, r)
	if err != nil {
		writeCodeSessionWorkerBodyReadError(w, r, err)
		return
	}
	if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, input.WorkerEpoch) {
		return
	}
	updated, err := h.db.UpdateCodeSessionWorkerState(r.Context(), codeSessionID, input)
	if err != nil {
		h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not update code session worker")
		return
	}
	if input.WorkerStatus != nil {
		if err := h.service.syncPublicSessionFromWorker(r.Context(), updated, *input.WorkerStatus); err != nil {
			httpapi.LogFailure(h.logger, r, "sync public session status from worker", "code_session_id", codeSessionID, "session_id", updated.SessionExternalID, "worker_status", *input.WorkerStatus, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not sync code session worker status"))
			return
		}
		if *input.WorkerStatus == "idle" {
			h.scheduleSandboxQuiesceIfIdle(context.WithoutCancel(r.Context()), db.SandboxToolCallScope{
				OrganizationUUID: updated.OrganizationUUID, WorkspaceUUID: updated.WorkspaceUUID, CodeSessionID: updated.ExternalID,
			})
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, h.codeSessionWorkerState(updated, r, input.WorkerEpoch))
}

func (h *Handler) handleGetCodeSessionWorker(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	if _, ok := h.sessionIngressAccessClaims(w, r, codeSessionID, false); !ok {
		return
	}
	if _, _, ok := h.validateOptionalWorkerEpochRequest(w, r, codeSessionID); !ok {
		return
	}
	record, err := h.requireCodeSession(r.Context(), codeSessionID)
	if err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, codeSessionWorkerReadState(record))
}

func (h *Handler) handleCodeSessionWorkerInternalEvents(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.sessionIngressAccessClaims(w, r, codeSessionID, r.Method != http.MethodGet)
	if !ok {
		return
	}
	record, err := h.requireCodeSession(r.Context(), codeSessionID)
	if err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	if r.Method == http.MethodPost {
		body, err := readCodeSessionWorkerBody(w, r)
		if err != nil {
			h.logCodeSessionWorkerInternalEventsBadRequest(r, codeSessionID, nil, err)
			writeCodeSessionWorkerBodyReadError(w, r, err)
			return
		}
		epoch, err := parseRequiredWorkerEpochFromBody(body)
		if err != nil {
			h.logCodeSessionWorkerInternalEventsBadRequest(r, codeSessionID, body, err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
			return
		}
		if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, epoch) || !h.validateWorkerEpochValue(w, r, codeSessionID, epoch) {
			return
		}
		events, err := decodeCodeSessionWorkerInternalEventsPayload(codeSessionID, body)
		if err != nil {
			h.logCodeSessionWorkerInternalEventsBadRequest(r, codeSessionID, body, err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
			return
		}
		if trace.SpanFromContext(r.Context()).IsRecording() {
			internalTypes := make([]string, len(events))
			for i, event := range events {
				internalTypes[i] = event.EventType
			}
			annotateWorkerEventBatch(r.Context(), len(events), internalTypes)
		}
		created, err := h.service.eventPayloads.AppendInternal(r.Context(), record, epoch, events)
		if err != nil {
			if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
				h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append code session worker internal events")
				return
			}
			httpapi.LogFailure(h.logger, r, "append code session worker internal events", "code_session_id", codeSessionID, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append code session worker internal events"))
			return
		}
		if len(created) > 0 {
			if err := h.service.publishSubagentInternalEvents(r.Context(), record); err != nil {
				httpapi.LogFailure(h.logger, r, "publish subagent internal events after append", "code_session_id", codeSessionID, "session_id", record.SessionExternalID, "error", err)
			}
		}
		httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if r.Method != http.MethodGet {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed"))
		return
	}
	cursor, err := parseCodeSessionInternalEventsCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	if record.LastInternalSequenceNum <= cursor {
		httpapi.WriteJSON(w, http.StatusOK, codeSessionInternalEventsPageResponse{Data: []any{}})
		return
	}
	events, hasMore, err := h.service.eventPayloads.ListCodeSessionInternalEventsPage(r.Context(), db.ListCodeSessionInternalEventsPageParams{
		WorkspaceUUID:         record.WorkspaceUUID,
		CodeSessionUUID:       record.UUID,
		CodeSessionExternalID: codeSessionID,
		Subagents:             strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("subagents")), "true"),
		AfterSequence:         cursor,
		Limit:                 internalEventsPageSize,
	})
	if err != nil {
		httpapi.LogFailure(h.logger, r, "list code session worker internal events", "code_session_id", codeSessionID, "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not list code session worker internal events"))
		return
	}
	data := make([]any, 0, len(events))
	for _, event := range events {
		data = append(data, codeSessionInternalEventResponse(event))
	}
	var nextCursor *string
	if hasMore && len(events) > 0 {
		v := strconv.FormatInt(events[len(events)-1].SequenceNum, 10)
		nextCursor = &v
	}
	httpapi.WriteJSON(w, http.StatusOK, codeSessionInternalEventsPageResponse{Data: data, NextCursor: nextCursor})
}

type codeSessionInternalEventsPageResponse struct {
	Data       []any   `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

func (h *Handler) handleCodeSessionWorkerEventsStream(w http.ResponseWriter, r *http.Request) {
	requestCtx := r.Context()
	ctx, cancel := httpapi.StreamContext(requestCtx)
	defer cancel()
	r = r.WithContext(ctx)
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, authorized := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !authorized {
		return
	}
	codeSession, err := h.requireCodeSession(r.Context(), codeSessionID)
	if err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	epoch, hasEpoch, ok := h.validateOptionalWorkerEpochRequest(w, r, codeSessionID)
	if !ok {
		return
	}
	validatedEpoch := hasEpoch
	if hasEpoch && !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, epoch) {
		return
	}
	if !hasEpoch && claims.WorkerEpoch > 0 {
		epoch = claims.WorkerEpoch
		hasEpoch = true
	}
	if err = parseCodeSessionWorkerStreamFromSequence(r); err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	if !hasEpoch || epoch <= 0 {
		h.writeWorkerEpochDBError(w, r, codeSessionID, db.ErrWorkerEpochMismatch, "Could not connect code session worker stream")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Streaming is not supported"))
		return
	}
	if !validatedEpoch && !h.validateWorkerEpochValue(w, r, codeSessionID, epoch) {
		return
	}
	defer h.service.reclaimClosedSubscription(codeSession)
	subscription, err := h.service.workerEvents.Subscribe(r.Context(), codeSessionID)
	if err != nil {
		h.errorAdapter.Write(w, r, workerEventStreamUnavailable(err))
		return
	}
	if err := h.db.MarkCodeSessionWorkerConnectedForEpoch(r.Context(), codeSessionID, epoch); err != nil {
		if closeErr := subscription.Close(); closeErr != nil {
			h.logger.WarnContext(r.Context(), "close code session worker event subscription", "code_session_id", codeSessionID, "error", closeErr)
		}
		h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not connect code session worker stream")
		return
	}
	disconnect := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := h.db.MarkCodeSessionWorkerDisconnectedForEpoch(ctx, codeSessionID, epoch); err != nil && !errors.Is(err, db.ErrNotFound) && !errors.Is(err, db.ErrWorkerEpochMismatch) {
			httpapi.LogFailure(h.logger, r.WithContext(requestCtx), "mark code session worker stream disconnected", "code_session_id", codeSessionID, "error", err)
		}
	}
	deliveries := &workerStreamDeliveries{}
	defer h.service.redeliverAbandonedWorkerEvents(codeSession, epoch, deliveries)
	streamStartedAt := time.Now()
	defer httpapi.ObserveSSEStream(r.Context(), "worker")()
	defer disconnect()
	defer func() {
		if err := subscription.Close(); err != nil {
			h.logger.WarnContext(r.Context(), "close code session worker event subscription", "code_session_id", codeSessionID, "error", err)
		}
	}()
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	h.logger.InfoContext(r.Context(), "code session worker stream opened", "code_session_id", codeSessionID, "session_id", codeSession.SessionExternalID, "worker_epoch", epoch)
	h.streamCodeSessionWorkerEvents(r.Context(), w, flusher, subscription, deliveries, codeSession, epoch)
	h.logger.InfoContext(r.Context(), "code session worker stream closed", "code_session_id", codeSessionID, "session_id", codeSession.SessionExternalID, "worker_epoch", epoch,
		"close_reason", workerStreamCloseReason(requestCtx, r.Context()), "duration_s", time.Since(streamStartedAt).Seconds())
}

func workerStreamCloseReason(requestCtx, streamCtx context.Context) string {
	switch {
	case requestCtx.Err() != nil:
		return "client_closed"
	case streamCtx.Err() != nil:
		return "server_shutdown"
	default:
		return "server_closed"
	}
}

func (h *Handler) handleCodeSessionWorkerRegister(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")

	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	if err := validateCodeSessionWorkerRegisterBody(w, r, codeSessionID); err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	binding := db.CodeSessionWorkerBinding{
		TokenSessionID: codeSessionID,
		AuthMode:       "session_ingress_token",
		Subject:        codeSessionID,
		Issuer:         "claude-api-server",
	}
	var epoch int64
	timings, err := h.service.workerLeaseTimings(r.Context(), codeSessionID)
	if err == nil && claims.WorkerEpoch > 0 {
		epoch, _, err = h.db.RegisterCodeSessionWorkerAtEpoch(
			r.Context(), codeSessionID, claims.WorkerEpoch, binding, timings.TTL,
		)
	} else if err == nil {
		// Legacy credentials issued before worker epochs were bound to JWT claims
		// retain the original monotonic register behavior until their next rotation.
		epoch, _, err = h.db.RegisterCodeSessionWorker(r.Context(), codeSessionID, binding, timings.TTL)
	}
	if err != nil {
		h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not register code session worker")
		return
	}
	observeWorkerRegistered(r.Context(), claims)
	response := map[string]any{"worker_epoch": strconv.FormatInt(epoch, 10), "observability_enabled": h.cfg.Observability.Enabled}
	if export := h.traceExportSettings(r.Context(), claims.OrganizationUUID, claims.WorkspaceUUID); export != nil {
		response["trace_export"] = export
	}
	httpapi.WriteJSON(w, http.StatusOK, response)
}

func (h *Handler) streamCodeSessionWorkerEvents(ctx context.Context, w io.Writer, flusher http.Flusher,
	subscription workerevents.Subscription, deliveries *workerStreamDeliveries, codeSession db.CodeSession, epoch int64) {

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	epochValidation := time.NewTicker(workerEpochValidationInterval)
	defer epochValidation.Stop()
	// 消息分支的 epoch 校验与 ticker 共享同一过期窗口：距上次校验不足一个间隔时
	// 直接复用结果，避免每条事件一次同步 DB 查询。
	var lastEpochValidation time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case err, open := <-subscription.Errors():
			if open && err != nil && !errors.Is(err, context.Canceled) {
				h.logger.WarnContext(ctx, "consume code session worker event", "code_session_id", codeSession.ExternalID, "error", err)
			}
			return
		case delivery, open := <-subscription.Messages():
			if !open {
				return
			}
			deliveries.track(delivery.AckSubject)
			if time.Since(lastEpochValidation) >= workerEpochValidationInterval {
				if err := h.db.ValidateCodeSessionWorkerEpoch(ctx, codeSession.ExternalID, epoch); err != nil {
					return
				}
				lastEpochValidation = time.Now()
			}
			envelope := delivery.Envelope
			if envelope.Version != 2 || envelope.CodeSessionID != codeSession.ExternalID {
				h.logger.WarnContext(ctx, "reject code session worker event envelope", "code_session_id", codeSession.ExternalID, "event_id", envelope.EventID)
				return
			}
			if envelope.IsExpired(time.Now().UTC()) {
				if err := h.service.expireWorkerEvent(ctx, codeSession, envelope); err != nil {
					h.logger.ErrorContext(ctx, "expire code session worker event", "code_session_id", codeSession.ExternalID, "error", err)
				}
				return
			}
			loaded, loadErr := h.service.loadOffloadedPayload(ctx, envelope)
			if loadErr != nil {
				h.logger.ErrorContext(ctx, "load offloaded code session worker event", "code_session_id", codeSession.ExternalID, "event_id", envelope.EventID, "error", loadErr)
				return
			}
			envelope = loaded
			// ACK 映射的 key 与 SSE event_id 必须一致：worker 回执携带的是它从 SSE
			// 看到的 ID，两者共用同一推导，避免回执查不到映射而被忽略。
			event := codeSessionEventFromWorkerEnvelope(envelope)
			eventID := codeSessionWorkerSSEEventID(event)
			cleanupJobID := ""
			if envelope.PayloadRef != nil {
				cleanupJobID = envelope.PayloadRef.CleanupJobID
			}
			var publicEvent struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(envelope.Payload, &publicEvent); err != nil {
				h.logger.ErrorContext(ctx, "decode code session worker event ID", "code_session_id", codeSession.ExternalID, "event_id", eventID, "error", err)
				return
			}
			if err := h.service.workerEventAcks.Put(ctx, codeSession.ExternalID, epoch, eventID, workerevents.AckRef{AckSubject: delivery.AckSubject, CleanupJobID: cleanupJobID, PublicEventID: publicEvent.ID, Lane: delivery.Lane, PublishedAt: delivery.PublishedAt, TraceParent: delivery.TraceParent}); err != nil {
				h.logger.WarnContext(ctx, "store code session worker event ACK", "code_session_id", codeSession.ExternalID, "event_id", eventID, "error", err)
				return
			}
			h.observeWorkerEventDelivery(ctx, codeSession, epoch, delivery, eventID)
			if err := writeCodeSessionWorkerSSEEvent(w, flusher, event); err != nil {
				// 保留到 TTL：旧连接写失败时，新连接可能已重投并覆盖同一个 key。
				// 无条件删除会抹掉新投递的 ACK 定位；未 flush 的映射本身不会 ACK 消息。
				return
			}
		case <-keepAlive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-epochValidation.C:
			if err := h.db.ValidateCodeSessionWorkerEpoch(ctx, codeSession.ExternalID, epoch); err != nil {
				return
			}
			lastEpochValidation = time.Now()
		}
	}
}

func codeSessionEventFromWorkerEnvelope(envelope workerevents.EnvelopeV1) db.CodeSessionEvent {
	var payloadUUID *string
	if envelope.PayloadEventID != "" {
		value := envelope.PayloadEventID
		payloadUUID = &value
	}
	return db.CodeSessionEvent{ExternalID: envelope.EventID, CodeSessionExternalID: envelope.CodeSessionID, SequenceNum: envelope.SequenceNum, EventType: envelope.EventType, EventSubtype: envelope.EventSubtype, PayloadUUID: payloadUUID, Payload: envelope.Payload}
}

func (h *Handler) handleCodeSessionWorkerEvents(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	workerReq, err := httpapi.DecodeObjectBodyAs[codeSessionWorkerEventsBody](w, r, maxIngressBodySize)
	if err != nil {
		writeCodeSessionWorkerBodyReadError(w, r, err)
		return
	}
	if workerReq.WorkerEpoch <= 0 {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "worker_epoch must be a positive integer"))
		return
	}
	if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, int64(workerReq.WorkerEpoch)) {
		return
	}
	if len(workerReq.Events) == 0 {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "events must be a non-empty array"))
		return
	}
	if err := h.service.AppendWorkerOutputEventsForEpoch(r.Context(), codeSessionStreamRouteFromClaims(claims), int64(workerReq.WorkerEpoch), workerReq.Events); err != nil {
		if errors.Is(err, ErrProtocol) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
			return
		}
		if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
			h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append code session worker events")
			return
		}
		if errors.Is(err, ErrWorkerEventUnavailable) {
			httpapi.LogFailure(h.logger, r, "publish code session worker response", "code_session_id", codeSessionID, "error", err)
			h.errorAdapter.Write(w, r, err)
			return
		}
		httpapi.LogFailure(h.logger, r, "append code session worker events", "code_session_id", codeSessionID, "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append code session worker events"))
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleCodeSessionWorkerDelivery(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, authorized := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !authorized {
		return
	}
	workerReq, ok := h.requireWorkerEpochBody(w, r, codeSessionID)
	if !ok {
		return
	}
	if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, workerReq.epoch) {
		return
	}
	updates, err := decodeCodeSessionWorkerDeliveryPayload(workerReq.body)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	result, err := h.service.applyWorkerDeliveryUpdates(r.Context(), codeSessionID, workerReq.epoch, updates)
	if err != nil {
		if errors.Is(err, db.ErrInvalidState) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "delivery updates are invalid"))
			return
		}
		if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
			h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not apply code session worker delivery")
			return
		}
		if errors.Is(err, ErrWorkerEventUnavailable) {
			httpapi.LogFailure(h.logger, r, "acknowledge code session worker event", "code_session_id", codeSessionID, "error", err)
			h.errorAdapter.Write(w, r, err)
			return
		}
		httpapi.LogFailure(h.logger, r, "apply code session worker delivery", "code_session_id", codeSessionID, "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not apply code session worker delivery"))
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"applied": result.Applied,
		"ignored": result.Ignored,
	})
}

func (h *Handler) handleCodeSessionWorkerDiagnostics(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	workerReq, ok := h.requireWorkerEpochBody(w, r, codeSessionID)
	if !ok {
		return
	}
	if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, workerReq.epoch) {
		return
	}
	payloads, err := decodeDiagLogPayload(workerReq.body)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	route := codeSessionStreamRouteFromClaims(claims)
	for _, payload := range payloads {
		if err := h.service.AppendWorkerEventForEpoch(r.Context(), route, workerReq.epoch, payload); err != nil {
			if errors.Is(err, ErrProtocol) {
				httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
				return
			}
			if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
				h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append code session worker diagnostics")
				return
			}
			httpapi.LogFailure(h.logger, r, "append code session worker diagnostic log", "code_session_id", codeSessionID, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append code session worker diagnostics"))
			return
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleCodeSessionWorkerHeartbeat(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, authorized := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !authorized {
		return
	}
	input, err := decodeCodeSessionWorkerHeartbeatBody(w, r, codeSessionID)
	if err != nil {
		writeCodeSessionWorkerBodyReadError(w, r, err)
		return
	}
	if !h.validateClaimedWorkerEpoch(w, r, codeSessionID, claims, input.WorkerEpoch) {
		return
	}
	expiresAt, err := h.db.RecordCodeSessionWorkerHeartbeat(r.Context(), codeSessionID, input.WorkerEpoch, leaseTimingsForTransport)
	if err != nil {
		var heartbeatErr *db.CodeSessionWorkerHeartbeatError
		if errors.As(err, &heartbeatErr) && (errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrWorkerLeaseExpired)) {
			h.logger.WarnContext(r.Context(), "code session worker heartbeat rejected", "request_id", httpapi.RequestID(r.Context()), "code_session_id", codeSessionID, "provided_epoch", heartbeatErr.ProvidedEpoch, "current_epoch", heartbeatErr.CurrentEpoch, "worker_lease_expires_at", workerLeaseTimeText(heartbeatErr.WorkerLeaseExpiresAt), "reason", heartbeatErr.Err)
		}
		if errors.Is(err, db.ErrWorkerNotRegistered) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "Code session worker not registered"))
			return
		}
		if errors.Is(err, db.ErrWorkerLeaseExpired) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusGone, "session_expired", "Code session worker lease expired"))
			return
		}
		if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
			h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not record code session worker heartbeat")
			return
		}
		httpapi.LogFailure(h.logger, r, "touch code session worker heartbeat", "code_session_id", codeSessionID, "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not record code session worker heartbeat"))
		return
	}
	if err := h.extendCodeSessionSandboxTimeout(r.Context(), codeSessionID); err != nil {
		httpapi.LogFailure(h.logger, r, "extend code session sandbox timeout", "code_session_id", codeSessionID, "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusServiceUnavailable, "api_error", "Could not extend code session sandbox timeout"))
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "worker_lease_expires_at": expiresAt.Format(time.RFC3339Nano)})
}

func (h *Handler) extendCodeSessionSandboxTimeout(ctx context.Context, codeSessionID string) error {
	codeSession, found, err := h.db.GetCodeSession(ctx, codeSessionID)
	if err != nil {
		return fmt.Errorf("load code session: %w", err)
	}
	if !found || usesBrainClaimTransport(codeSession) {
		return nil
	}
	sandbox, err := h.db.GetRenewableEnvironmentSandboxForCodeSession(ctx, codeSessionID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve active sandbox: %w", err)
	}
	return h.renewSandboxTimeout(ctx, sandbox)
}

func (h *Handler) renewSandboxTimeout(ctx context.Context, sandbox db.EnvironmentSandbox) error {
	return h.renewSandboxTimeoutWithPhase(ctx, sandbox, db.SandboxPhaseIdleRunning)
}

func (h *Handler) leaseStore() sandboxruntime.LeaseStore {
	if h.db == nil {
		return nil
	}
	return h.db
}

func (h *Handler) renewSandboxTimeoutWithPhase(ctx context.Context, sandbox db.EnvironmentSandbox, phase string) error {
	if h.sandboxTimeoutExtender == nil {
		return errors.New("sandbox timeout extender is not configured")
	}
	return h.sandboxRenewals.renew(ctx, h.leaseStore(), h.sandboxTimeoutExtender, sandbox, h.cfg.E2B.SandboxTimeout, phase)
}

func (h *Handler) renewRunningSandboxTimeoutWithPhase(ctx context.Context, sandbox db.EnvironmentSandbox, phase string) error {
	if h.sandboxTimeoutExtender == nil {
		return errors.New("sandbox timeout extender is not configured")
	}
	return h.sandboxRenewals.renewRunning(ctx, h.leaseStore(), h.sandboxTimeoutExtender, sandbox, h.cfg.E2B.SandboxTimeout, phase)
}

func (h *Handler) renewStaleSandboxTimeout(ctx context.Context, sandbox db.EnvironmentSandbox) (bool, error) {
	now := time.Now()
	if sandboxLeaseFresh(sandbox, now, h.cfg.E2B.SandboxTimeout) {
		if sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" {
			h.sandboxRenewals.record(*sandbox.ProviderSandboxID, sandbox.LeaseExpiresAt.Add(-h.cfg.E2B.SandboxTimeout), sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
		}
		return false, nil
	}
	if sandbox.State != "paused" && sandbox.ProviderSandboxID != nil && h.sandboxRenewals.fresh(*sandbox.ProviderSandboxID, now, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout)) {
		return false, nil
	}
	if err := h.renewSandboxTimeoutWithPhase(ctx, sandbox, db.SandboxPhaseIdleRunning); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Handler) renewStaleRunningSandboxTimeout(ctx context.Context, sandbox db.EnvironmentSandbox, phase string) (bool, error) {
	if sandbox.State != "running" || sandbox.PausePending {
		return false, db.ErrSandboxNotRunning
	}
	now := time.Now()
	if sandboxLeaseFresh(sandbox, now, h.cfg.E2B.SandboxTimeout) {
		if sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" {
			h.sandboxRenewals.record(*sandbox.ProviderSandboxID, sandbox.LeaseExpiresAt.Add(-h.cfg.E2B.SandboxTimeout), sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
		}
		return false, nil
	}
	if sandbox.ProviderSandboxID != nil && h.sandboxRenewals.fresh(*sandbox.ProviderSandboxID, now, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout)) {
		return false, nil
	}
	if err := h.renewRunningSandboxTimeoutWithPhase(ctx, sandbox, phase); err != nil {
		return false, err
	}
	return true, nil
}

func (h *Handler) handleSessionIngressEvents(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	if _, err := h.requireCodeSession(r.Context(), codeSessionID); err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	payloads, err := decodeIngressEventsBody(w, r)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	for _, payload := range payloads {
		if err := h.appendSessionIngressEvent(r, claims, payload); err != nil {
			if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
				h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append session ingress event")
				return
			}
			if errors.Is(err, ErrProtocol) {
				httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
				return
			}
			httpapi.LogFailure(h.logger, r, "append code session http ingress event", "code_session_id", codeSessionID, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append session ingress events"))
			return
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleSessionIngressDiagLogs(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	if _, err := h.requireCodeSession(r.Context(), codeSessionID); err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	payloads, err := decodeDiagLogBody(w, r)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	for _, payload := range payloads {
		if err := h.appendSessionIngressEvent(r, claims, payload); err != nil {
			if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
				h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append session ingress event")
				return
			}
			if errors.Is(err, ErrProtocol) {
				httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
				return
			}
			httpapi.LogFailure(h.logger, r, "append code session diag log", "code_session_id", codeSessionID, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append session ingress diag logs"))
			return
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleSessionIngressPersistence(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.sessionIngressAccessClaims(w, r, codeSessionID, r.Method != http.MethodGet)
	if !ok {
		return
	}
	if _, err := h.requireCodeSession(r.Context(), codeSessionID); err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	if r.Method == http.MethodGet {
		httpapi.WriteJSON(w, http.StatusOK, map[string]any{"events": []any{}})
		return
	}
	if r.Body == nil || r.ContentLength == 0 {
		httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	payloads, err := decodeIngressEventsBody(w, r)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	for _, payload := range payloads {
		if err := h.appendSessionIngressEvent(r, claims, payload); err != nil {
			if errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrNotFound) {
				h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not append session ingress event")
				return
			}
			httpapi.LogFailure(h.logger, r, "append code session persistence event", "code_session_id", codeSessionID, "error", err)
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not append session ingress event"))
			return
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleSessionContext(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	if _, ok := h.sessionIngressAccessClaims(w, r, codeSessionID, false); !ok {
		return
	}
	record, err := h.requireCodeSession(r.Context(), codeSessionID)
	if err != nil {
		h.writeIngressLoadError(w, r, err)
		return
	}
	threadID := strings.TrimSpace(r.Header.Get(runtimeThreadHeader))
	record, err = h.runtimeSessionToolContext(r.Context(), record, threadID)
	if err != nil {
		h.writeIngressLoadError(w, r, mapSessionToolContextLoadError(err, codeSessionID, threadID))
		return
	}
	sessionContext, err := sessionContextFromCodeSession(record, MCPRuntimeIdentity{
		CodeSessionID:       record.ExternalID,
		SessionIngressToken: auth.ExtractAPIKey(r),
		APIBaseURL:          h.cfg.CodeSession.SandboxAPIBaseURL,
		InteractiveOAuth:    h.service.allowsToolOAuth(r.Context(), record),
	}, h.cfg, h.service.builtinTools())
	if err != nil {
		h.errorAdapter.Write(w, r, sessionMCPConfigFailure(err))
		return
	}
	external, err := h.service.selfHostedCodeSession(r.Context(), record.ExternalID)
	if err != nil {
		h.errorAdapter.Write(w, r, sessionMCPConfigFailure(err))
		return
	}
	if external {
		delete(sessionContext, "runtime_tool_permissions")
	}
	if usesBrainClaimTransport(record) {
		models, err := h.service.modelCatalog(r.Context(), record)
		if err != nil {
			h.errorAdapter.Write(w, r, sessionModelBackendsFailure(err))
			return
		}
		sessionContext["models"] = models
	}
	billingContext, err := h.service.billingContext(r.Context(), record)
	if err != nil {
		h.errorAdapter.Write(w, r, sessionBillingContextFailure(err))
		return
	}
	sessionContext["billing"] = billingContext
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, map[string]any{
		"session_context": sessionContext,
	})
}

func sessionContextFromCodeSession(record db.CodeSession, identity MCPRuntimeIdentity, cfg config.Config, catalog builtinToolCatalog) (map[string]any, error) {
	var metadata struct {
		Config json.RawMessage `json:"config"`
	}
	if len(record.Metadata) > 0 {
		if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
			return nil, err
		}
	}
	mcpConfig, err := BuildMCPRuntimeConfig(metadata.Config, identity, cfg.Tunnel)
	if err != nil {
		return nil, err
	}
	if len(mcpConfig) == 0 {
		mcpConfig = json.RawMessage(`{}`)
	}
	var permissions toolPermissionSnapshot
	if len(metadata.Config) > 0 {
		if err := json.Unmarshal(metadata.Config, &permissions); err != nil {
			return nil, err
		}
	}
	config := codeSessionConfig(record.Metadata)
	sessionContext := map[string]any{
		"cwd":                      record.WorkDir,
		"system_prompt":            stringField(config, "system_prompt"),
		"runtime_skills":           config["runtime_skills"],
		"runtime_tools":            catalog.runtimeTools(permissions.Tools),
		"runtime_tool_permissions": catalog.toolPolicies(permissions.Tools),
		"subagents":                config["subagents"],
		"outcomes":                 arrayConfigValue(config["outcomes"]),
		"custom_system_prompt":     stringField(config, "custom_system_prompt"),
		"append_system_prompt":     stringField(config, "append_system_prompt"),
		"memory_catalog_prompt":    stringField(config, "memory_catalog_prompt"),
		"model":                    firstNonEmpty(record.Model, stringField(config, "model")),
		"mcp_config":               mcpConfig,
	}
	if effort := stringField(config, "model_effort"); effort != "" {
		sessionContext["model_effort"] = effort
	}
	return sessionContext, nil
}

func (h *Handler) codeSessionWorkerState(record db.CodeSession, r *http.Request, epoch int64) map[string]any {
	if epoch <= 0 {
		epoch = record.CurrentWorkerEpoch
	}
	epochText := strconv.FormatInt(epoch, 10)
	baseURL := h.codeSessionResponseBaseURL(r)
	return map[string]any{
		"ok":             true,
		"session_id":     record.ExternalID,
		"status":         record.ConnectionStatus,
		"worker_epoch":   epochText,
		"connection_url": strings.TrimRight(baseURL, "/") + r.URL.Path,
		"worker": map[string]any{
			"external_metadata":       rawJSONObjectValue(record.WorkerExternalMetadata),
			"internal_metadata":       nil,
			"worker_epoch":            epochText,
			"worker_status":           record.WorkerStatus,
			"requires_action_details": rawJSONValue(record.WorkerRequiresActionDetails),
		},
	}
}

func codeSessionWorkerReadState(record db.CodeSession) map[string]any {
	worker := map[string]any{}
	if metadata, ok := rawNonEmptyJSONObjectValue(record.WorkerExternalMetadata); ok {
		worker["external_metadata"] = metadata
	}
	return map[string]any{"worker": worker}
}

func rawJSONValue(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	return copyRawMessage(raw)
}

func rawJSONObjectValue(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage(`{}`)
	}
	return copyRawMessage(raw)
}

func rawNonEmptyJSONObjectValue(raw json.RawMessage) (json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, false
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || len(object) == 0 {
		return nil, false
	}
	return copyRawMessage(raw), true
}

func (h *Handler) codeSessionResponseBaseURL(r *http.Request) string {
	return httpapi.RequestBaseURL(r)
}

func writeCodeSessionWorkerSSEEvent(w io.Writer, flusher http.Flusher, event db.CodeSessionEvent) error {
	envelope := map[string]any{
		"event_id":     codeSessionWorkerSSEEventID(event),
		"event_type":   event.EventType,
		"payload":      event.Payload,
		"sequence_num": event.SequenceNum,
		"session_id":   event.CodeSessionExternalID,
		"type":         event.EventType,
	}
	if event.EventSubtype != "" {
		envelope["event_subtype"] = event.EventSubtype
	}
	data, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, "id: "+strconv.FormatInt(event.SequenceNum, 10)+"\n"); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "event: client_event\n"); err != nil {
		return err
	}
	if _, err := io.WriteString(w, "data: "+string(data)+"\n\n"); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

func codeSessionWorkerSSEEventID(event db.CodeSessionEvent) string {
	if event.PayloadUUID != nil {
		if value := strings.TrimSpace(*event.PayloadUUID); value != "" {
			return value
		}
	}
	return event.ExternalID
}

func codeSessionConfig(metadata json.RawMessage) map[string]any {
	object := rawObject(metadata)
	config, ok := object["config"].(map[string]any)
	if !ok || config == nil {
		return map[string]any{}
	}
	return config
}

func arrayConfigValue(value any) []any {
	items, ok := value.([]any)
	if !ok {
		return []any{}
	}
	return items
}

func (h *Handler) getCodeSession(ctx context.Context, codeSessionID string) (db.CodeSession, bool, error) {
	if h.loadCodeSession != nil {
		return h.loadCodeSession(ctx, codeSessionID)
	}
	return h.db.GetCodeSession(ctx, codeSessionID)
}

func (h *Handler) getSessionThread(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (db.SessionThread, error) {
	if h.loadSessionThread != nil {
		return h.loadSessionThread(ctx, workspaceUUID, sessionExternalID, threadExternalID)
	}
	return h.db.GetSessionThread(ctx, workspaceUUID, sessionExternalID, threadExternalID)
}

func (h *Handler) getSessionCore(ctx context.Context, workspaceUUID, sessionExternalID string) (db.Session, bool, error) {
	if h.loadSessionCore != nil {
		return h.loadSessionCore(ctx, workspaceUUID, sessionExternalID)
	}
	return h.db.GetSessionCore(ctx, workspaceUUID, sessionExternalID)
}

func (h *Handler) requireCodeSession(ctx context.Context, codeSessionID string) (db.CodeSession, error) {
	record, found, err := h.getCodeSession(ctx, codeSessionID)
	if err != nil {
		return db.CodeSession{}, mapCodeSessionLoadError(err, codeSessionID)
	}
	if !found {
		return db.CodeSession{}, codeSessionNotFound(nil)
	}
	return record, nil
}

func (h *Handler) writeIngressLoadError(w http.ResponseWriter, r *http.Request, err error) {
	h.errorAdapter.Write(w, r, err)
}

type codeSessionWorkerEpochBody struct {
	body  []byte
	epoch int64
}

type codeSessionWorkerHeartbeatBody struct {
	SessionID   string `json:"session_id"`
	WorkerEpoch int64  `json:"worker_epoch"`
}

type codeSessionWorkerRequiresActionDetails struct {
	ToolName          *string                    `json:"tool_name,omitempty"`
	ActionDescription *string                    `json:"action_description,omitempty"`
	ToolUseID         *string                    `json:"tool_use_id,omitempty"`
	RequestID         *string                    `json:"request_id,omitempty"`
	Input             map[string]json.RawMessage `json:"input,omitempty"`
}

type codeSessionWorkerStateBody struct {
	WorkerEpoch           int64                                   `json:"worker_epoch"`
	WorkerStatus          string                                  `json:"worker_status"`
	RequiresActionDetails *codeSessionWorkerRequiresActionDetails `json:"requires_action_details"`
	ExternalMetadata      map[string]json.RawMessage              `json:"external_metadata"`
}

func (h *Handler) requireWorkerEpochBody(w http.ResponseWriter, r *http.Request, codeSessionID string) (codeSessionWorkerEpochBody, bool) {
	body, err := readCodeSessionWorkerBody(w, r)
	if err != nil {
		writeCodeSessionWorkerBodyReadError(w, r, err)
		return codeSessionWorkerEpochBody{}, false
	}
	epoch, ok := h.validateWorkerEpochBody(w, r, codeSessionID, body)
	if !ok {
		return codeSessionWorkerEpochBody{}, false
	}
	return codeSessionWorkerEpochBody{body: body, epoch: epoch}, true
}

func (h *Handler) validateWorkerEpochBody(w http.ResponseWriter, r *http.Request, codeSessionID string, body []byte) (int64, bool) {
	epoch, err := parseRequiredWorkerEpochFromBody(body)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return 0, false
	}
	if !h.validateWorkerEpochValue(w, r, codeSessionID, epoch) {
		return 0, false
	}
	return epoch, true
}

func (h *Handler) validateOptionalWorkerEpochRequest(w http.ResponseWriter, r *http.Request, codeSessionID string) (int64, bool, bool) {
	epoch, found, err := parseOptionalWorkerEpochFromRequest(r)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return 0, false, false
	}
	if !found {
		return 0, false, true
	}
	if !h.validateWorkerEpochValue(w, r, codeSessionID, epoch) {
		return 0, true, false
	}
	return epoch, true, true
}

func (h *Handler) appendSessionIngressEvent(r *http.Request, claims SessionCredentialClaims, payload json.RawMessage) error {
	route := codeSessionStreamRouteFromClaims(claims)
	if claims.WorkerEpoch > 0 {
		return h.service.AppendWorkerEventForEpoch(r.Context(), route, claims.WorkerEpoch, payload)
	}
	return h.service.AppendWorkerEvent(r.Context(), route, payload)
}

func (h *Handler) validateClaimedWorkerEpoch(w http.ResponseWriter, r *http.Request, codeSessionID string, claims SessionCredentialClaims, epoch int64) bool {
	if claims.WorkerEpoch > 0 && claims.WorkerEpoch != epoch {
		h.writeWorkerEpochDBError(w, r, codeSessionID, db.ErrWorkerEpochMismatch, "Could not authorize code session worker epoch")
		return false
	}
	return true
}

func (h *Handler) validateWorkerEpochValue(w http.ResponseWriter, r *http.Request, codeSessionID string, epoch int64) bool {
	if err := h.db.ValidateCodeSessionWorkerEpoch(r.Context(), codeSessionID, epoch); err != nil {
		h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not validate code session worker epoch")
		return false
	}
	return true
}

func (h *Handler) writeWorkerEpochDBError(w http.ResponseWriter, r *http.Request, codeSessionID string, err error, internalMessage string) {
	if errors.Is(err, db.ErrNotFound) {
		h.writeIngressLoadError(w, r, mapCodeSessionLoadError(err, codeSessionID))
		return
	}
	if errors.Is(err, db.ErrWorkerEpochMismatch) {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusConflict, "conflict_error", "Worker epoch mismatch"))
		return
	}
	if errors.Is(err, db.ErrInvalidState) {
		h.writeIngressLoadError(w, r, codeSessionNotActive(err))
		return
	}
	if errors.Is(err, db.ErrWorkerLeaseExpired) {
		// 410 表示当前 epoch 已不可恢复，worker 必须重新 register 获取新 epoch。
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusGone, "session_expired", "Code session worker lease expired"))
		return
	}
	httpapi.LogFailure(h.logger, r, "code session worker epoch", "code_session_id", codeSessionID, "error", err)
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", internalMessage))
}

func workerLeaseTimeText(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.Format(time.RFC3339Nano)
}

func readCodeSessionWorkerBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxIngressBodySize)
	return io.ReadAll(r.Body)
}

func writeCodeSessionWorkerBodyReadError(w http.ResponseWriter, r *http.Request, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusRequestEntityTooLarge, "invalid_request_error", "Request body is too large"))
		return
	}
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
}

func (h *Handler) logCodeSessionWorkerInternalEventsBadRequest(r *http.Request, codeSessionID string, body []byte, err error) {
	path := ""
	if r.URL != nil {
		path = r.URL.Path
	}
	h.logger.WarnContext(
		r.Context(),
		"code session worker internal events bad request",
		"request_id", httpapi.RequestID(r.Context()),
		"method", r.Method,
		"path", path,
		"code_session_id", codeSessionID,
		"content_type", r.Header.Get("Content-Type"),
		"content_length", r.ContentLength,
		"body_bytes", len(body),
		"error", err,
	)
}

func parseRequiredWorkerEpochFromBody(body []byte) (int64, error) {
	epoch, found, err := parseWorkerEpochFromJSONBody(body)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errors.New("worker_epoch is required")
	}
	return epoch, nil
}

func parseWorkerEpochFromJSONBody(body []byte) (int64, bool, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return 0, false, nil
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return 0, false, errors.New("Invalid JSON body")
	}
	raw, ok := envelope["worker_epoch"]
	if !ok {
		return 0, false, nil
	}
	epoch, err := parseWorkerEpochRaw(raw)
	if err != nil {
		return 0, true, err
	}
	return epoch, true, nil
}

func parseOptionalWorkerEpochFromRequest(r *http.Request) (int64, bool, error) {
	epoch, found, _, _, err := parseOptionalWorkerEpochFromRequestWithSource(r)
	return epoch, found, err
}

func parseOptionalWorkerEpochFromRequestWithSource(r *http.Request) (int64, bool, string, string, error) {
	value := ""
	source := ""
	if r.URL != nil {
		value = strings.TrimSpace(r.URL.Query().Get("worker_epoch"))
		if value != "" {
			source = "query:worker_epoch"
		}
	}
	if value == "" {
		for _, headerName := range []string{"x-worker-epoch", "worker-epoch", "worker_epoch"} {
			value = strings.TrimSpace(r.Header.Get(headerName))
			if value != "" {
				source = "header:" + headerName
				break
			}
		}
	}
	if value == "" {
		return 0, false, "", "", nil
	}
	epoch, err := parseWorkerEpochString(value)
	if err != nil {
		return 0, true, source, value, err
	}
	return epoch, true, source, value, nil
}

func parseCodeSessionWorkerStreamFromSequence(r *http.Request) error {
	value := strings.TrimSpace(r.URL.Query().Get("from_sequence_num"))
	if value == "" {
		value = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	if value == "" {
		return nil
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return errors.New("from_sequence_num must be a non-negative integer")
		}
	}
	if _, err := strconv.ParseInt(value, 10, 64); err != nil {
		return errors.New("from_sequence_num must be a non-negative integer")
	}
	return nil
}

func parseWorkerEpochRaw(raw json.RawMessage) (int64, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, errors.New("worker_epoch is required")
	}
	if raw[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return 0, errors.New("worker_epoch must be an integer")
		}
		return parseWorkerEpochString(value)
	}
	return parseWorkerEpochString(string(raw))
}

func parseWorkerEpochString(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("worker_epoch is required")
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return 0, errors.New("worker_epoch must be a positive integer")
		}
	}
	epoch, err := strconv.ParseInt(value, 10, 64)
	if err != nil || epoch <= 0 {
		return 0, errors.New("worker_epoch must be a positive integer")
	}
	return epoch, nil
}

func decodeIngressEventsBody(w http.ResponseWriter, r *http.Request) ([]json.RawMessage, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxIngressBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, errors.New("events body is required")
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err == nil && envelope != nil {
		if rawEvents, ok := envelope["events"]; ok {
			var events []json.RawMessage
			if err := json.Unmarshal(rawEvents, &events); err != nil || len(events) == 0 {
				return nil, errors.New("events must be a non-empty array")
			}
			return events, nil
		}
		if _, ok := envelope["type"]; ok {
			return []json.RawMessage{json.RawMessage(body)}, nil
		}
	}
	var events []json.RawMessage
	if err := json.Unmarshal(body, &events); err == nil && len(events) > 0 {
		return events, nil
	}
	return nil, errors.New("events must be an array or object")
}

func validateCodeSessionWorkerRegisterBody(w http.ResponseWriter, r *http.Request, codeSessionID string) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxIngressBodySize)
	var envelope struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil && !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON body")
	}
	if sessionID := strings.TrimSpace(envelope.SessionID); sessionID != "" && sessionID != codeSessionID {
		return errors.New("session_id does not match code session id")
	}
	return nil
}

func decodeCodeSessionWorkerHeartbeatBody(w http.ResponseWriter, r *http.Request, codeSessionID string) (codeSessionWorkerHeartbeatBody, error) {
	request, err := httpapi.DecodeObjectBodyAs[codeSessionWorkerHeartbeatBody](w, r, maxIngressBodySize)
	if err != nil {
		return codeSessionWorkerHeartbeatBody{}, err
	}
	if request.SessionID == "" {
		return codeSessionWorkerHeartbeatBody{}, errors.New("session_id is required")
	}
	if request.SessionID != codeSessionID {
		return codeSessionWorkerHeartbeatBody{}, errors.New("session_id does not match code session id")
	}
	if request.WorkerEpoch <= 0 {
		return codeSessionWorkerHeartbeatBody{}, errors.New("worker_epoch must be a positive integer")
	}
	return *request, nil
}

func decodeCodeSessionWorkerStateBody(w http.ResponseWriter, r *http.Request) (db.UpdateCodeSessionWorkerStateInput, error) {
	request, err := httpapi.DecodeObjectBodyAs[codeSessionWorkerStateBody](w, r, maxIngressBodySize)
	if err != nil {
		return db.UpdateCodeSessionWorkerStateInput{}, err
	}

	if request.WorkerEpoch <= 0 {
		return db.UpdateCodeSessionWorkerStateInput{}, errors.New("worker_epoch must be a positive integer")
	}
	input := db.UpdateCodeSessionWorkerStateInput{WorkerEpoch: request.WorkerEpoch}

	if request.WorkerStatus != "" {
		if !validWorkerStatus(request.WorkerStatus) {
			return db.UpdateCodeSessionWorkerStateInput{}, errors.New("worker_status must be one of: idle, running, requires_action")
		}
		input.WorkerStatus = &request.WorkerStatus
	}

	if request.RequiresActionDetails != nil {
		details, err := json.Marshal(request.RequiresActionDetails)
		if err != nil {
			return db.UpdateCodeSessionWorkerStateInput{}, errors.New("requires_action_details must be an object")
		}
		input.RequiresActionDetailsSet = true
		input.RequiresActionDetails = details
	}

	if request.ExternalMetadata != nil {
		metadata, err := json.Marshal(request.ExternalMetadata)
		if err != nil {
			return db.UpdateCodeSessionWorkerStateInput{}, errors.New("external_metadata must be an object")
		}
		input.ExternalMetadataSet = true
		input.ExternalMetadata = metadata
	}

	return input, nil
}

func validWorkerStatus(status string) bool {
	switch status {
	case "idle", "running", "requires_action":
		return true
	default:
		return false
	}
}

func copyRawMessage(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	copied := make([]byte, len(raw))
	copy(copied, raw)
	return json.RawMessage(copied)
}

type codeSessionWorkerEventsBody struct {
	WorkerEpoch workerEpoch         `json:"worker_epoch"`
	Events      []workerOutputEvent `json:"events"`
}

type workerEpoch int64

func (epoch *workerEpoch) UnmarshalJSON(data []byte) error {
	value, err := parseWorkerEpochRaw(data)
	if err != nil {
		return err
	}
	*epoch = workerEpoch(value)
	return nil
}

func decodeCodeSessionWorkerDeliveryPayload(body []byte) ([]workerDeliveryUpdate, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, errors.New("delivery body is required")
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, errors.New("Invalid JSON body")
	}
	rawUpdates, ok := envelope["updates"]
	if !ok {
		return nil, errors.New("updates must be a non-empty array")
	}
	var items []struct {
		EventID string `json:"event_id"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(rawUpdates, &items); err != nil || items == nil {
		return nil, errors.New("updates must be a non-empty array")
	}
	if len(items) == 0 {
		return nil, errors.New("updates must be a non-empty array")
	}
	if len(items) > 64 {
		return nil, errors.New("updates must contain at most 64 items")
	}
	updates := make([]workerDeliveryUpdate, 0, len(items))
	for _, item := range items {
		eventID := strings.TrimSpace(item.EventID)
		if eventID == "" {
			return nil, errors.New("updates[].event_id is required")
		}
		status := strings.TrimSpace(item.Status)
		switch status {
		case "received", "processing", "processed":
		default:
			return nil, errors.New("updates[].status must be received, processing, or processed")
		}
		updates = append(updates, workerDeliveryUpdate{
			EventID: eventID,
			Status:  status,
		})
	}
	return updates, nil
}

func decodeCodeSessionWorkerInternalEventsPayload(codeSessionID string, body []byte) ([]db.AppendCodeSessionInternalEventInput, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, errors.New("events body is required")
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return nil, errors.New("Invalid JSON body")
	}
	rawEvents, ok := envelope["events"]
	if !ok {
		return nil, errors.New("events is required")
	}
	if bytes.Equal(bytes.TrimSpace(rawEvents), []byte("null")) {
		return nil, errors.New("events must be an array")
	}
	var events []json.RawMessage
	if err := json.Unmarshal(rawEvents, &events); err != nil {
		return nil, errors.New("events must be an array")
	}
	inputs := make([]db.AppendCodeSessionInternalEventInput, 0, len(events))
	for _, raw := range events {
		input, err := decodeCodeSessionWorkerInternalEvent(codeSessionID, raw)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, input)
	}
	return inputs, nil
}

func decodeCodeSessionWorkerInternalEvent(codeSessionID string, raw json.RawMessage) (db.AppendCodeSessionInternalEventInput, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event is required")
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope == nil {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event must be an object")
	}
	rawPayload, ok := envelope["payload"]
	if !ok {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event payload is required")
	}
	var payloadSchema struct {
		Type    string `json:"type"`
		UUID    string `json:"uuid"`
		AgentID string `json:"agentId"`
	}
	if err := json.Unmarshal(rawPayload, &payloadSchema); err != nil {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event payload must be a json object")
	}
	meta, err := BuildEventMetadata(codeSessionID, "internal", rawPayload)
	if err != nil {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event payload must be a json object")
	}
	if eventType := strings.TrimSpace(payloadSchema.Type); !isCodeSessionInternalPayloadType(eventType) {
		if eventType == "" {
			return db.AppendCodeSessionInternalEventInput{}, errors.New("event payload type is required")
		}
		return db.AppendCodeSessionInternalEventInput{}, errors.New("unsupported internal event payload type")
	}
	payloadUUID := strings.TrimSpace(payloadSchema.UUID)
	if payloadUUID == "" {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event payload uuid is required")
	}
	isCompaction, err := optionalBoolRaw(envelope["is_compaction"], "is_compaction")
	if err != nil {
		return db.AppendCodeSessionInternalEventInput{}, err
	}
	agentID, err := optionalStringRaw(envelope["agent_id"], "agent_id")
	if err != nil {
		return db.AppendCodeSessionInternalEventInput{}, err
	}
	payloadAgentID := strings.TrimSpace(payloadSchema.AgentID)
	if agentID != "" && payloadAgentID != "" && agentID != payloadAgentID {
		return db.AppendCodeSessionInternalEventInput{}, errors.New("event agent_id and payload.agentId must match")
	}
	if agentID == "" {
		agentID = payloadAgentID
	}
	var agentIDPtr *string
	if agentID != "" {
		agentIDPtr = &agentID
	}
	eventMetadata, err := optionalJSONRaw(envelope["event_metadata"], "event_metadata")
	if err != nil {
		return db.AppendCodeSessionInternalEventInput{}, err
	}
	eventID, err := ids.New("csie_")
	if err != nil {
		return db.AppendCodeSessionInternalEventInput{}, err
	}
	return db.AppendCodeSessionInternalEventInput{
		ExternalID:     eventID,
		EventType:      meta.EventType,
		PayloadUUID:    payloadUUID,
		AgentID:        agentIDPtr,
		IsCompaction:   isCompaction,
		Payload:        meta.Payload,
		PayloadHash:    meta.PayloadHash,
		IdempotencyKey: meta.IdempotencyKey,
		EventMetadata:  eventMetadata,
	}, nil
}

func isCodeSessionInternalPayloadType(eventType string) bool {
	switch eventType {
	case "user", "assistant", "attachment", "system", "dsh_log":
		return true
	default:
		return false
	}
}

func optionalStringRaw(raw json.RawMessage, field string) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errors.New(field + " must be a string")
	}
	return strings.TrimSpace(value), nil
}

func optionalBoolRaw(raw json.RawMessage, field string) (bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, errors.New(field + " must be a boolean")
	}
	return value, nil
}

func optionalJSONRaw(raw json.RawMessage, field string) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New(field + " must be valid json")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New(field + " must contain a single json value")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

func parseCodeSessionInternalEventsCursor(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, errors.New("cursor must be a non-negative integer")
		}
	}
	cursor, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || cursor < 0 {
		return 0, errors.New("cursor must be a non-negative integer")
	}
	return cursor, nil
}

func codeSessionInternalEventResponse(event db.CodeSessionInternalEvent) map[string]any {
	response := map[string]any{
		"event_id":       event.ExternalID,
		"event_type":     event.EventType,
		"payload":        event.Payload,
		"event_metadata": nil,
		"is_compaction":  event.IsCompaction,
		"created_at":     formatTime(event.CreatedAt),
	}
	if len(bytes.TrimSpace(event.EventMetadata)) > 0 && !bytes.Equal(bytes.TrimSpace(event.EventMetadata), []byte("null")) {
		response["event_metadata"] = event.EventMetadata
	}
	if event.AgentID != nil && strings.TrimSpace(*event.AgentID) != "" {
		response["agent_id"] = strings.TrimSpace(*event.AgentID)
	}
	return response
}

func decodeDiagLogBody(w http.ResponseWriter, r *http.Request) ([]json.RawMessage, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxIngressBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return decodeDiagLogPayload(body)
}

func decodeDiagLogPayload(body []byte) ([]json.RawMessage, error) {
	var envelope struct {
		Lines []any `json:"lines"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &envelope); err != nil {
		return nil, errors.New("Invalid JSON body")
	}
	if len(envelope.Lines) == 0 {
		return nil, errors.New("lines must be a non-empty array")
	}
	payloads := make([]json.RawMessage, 0, len(envelope.Lines))
	for _, line := range envelope.Lines {
		payload, err := diagLogEvent(line)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, payload)
	}
	return payloads, nil
}

func diagLogEvent(line any) (json.RawMessage, error) {
	if object, ok := line.(map[string]any); ok {
		if strings.TrimSpace(stringField(object, "type")) == "env_manager_log" {
			if stringField(object, "uuid") == "" {
				object["uuid"] = uuid.NewV4().String()
			}
			return marshalRaw(object)
		}
	}
	return marshalRaw(map[string]any{
		"type": "env_manager_log",
		"uuid": uuid.NewV4().String(),
		"data": line,
	})
}
