package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

type toolCallSubmission struct {
	CallID    string          `json:"call_id"`
	Tool      string          `json:"tool"`
	Input     json.RawMessage `json:"input"`
	TimeoutMS int64           `json:"timeout_ms"`
}

type toolCallResponse struct {
	CallID       string          `json:"call_id"`
	CallUUID     string          `json:"call_uuid"`
	Attempt      int             `json:"attempt"`
	Tool         string          `json:"tool"`
	Input        json.RawMessage `json:"input,omitempty"`
	State        string          `json:"state"`
	DeadlineAt   time.Time       `json:"deadline_at"`
	CancelReason *string         `json:"cancel_reason,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
}

func toolCallReply(call db.SandboxToolCall) toolCallResponse {
	return toolCallResponse{CallID: call.ExternalID, CallUUID: call.UUID, Attempt: call.Attempt, Tool: call.ToolName, State: call.State, DeadlineAt: call.DeadlineAt, CancelReason: call.CancelReason, Result: call.Result}
}

func toolCallDone(state string) bool {
	switch state {
	case "succeeded", "failed", "cancelled", "expired", "lost":
		return true
	}
	return false
}

func writeToolCallJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}

func (h *Handler) registerToolCallRoutes(router chi.Router) {
	router.Route("/code/sandbox/tool-calls", func(r chi.Router) {
		r.Post("/claims", h.handleToolCallClaims)
		r.Post("/{call_uuid}/events", h.handleToolCallEvent)
		r.Put("/{call_uuid}/result", h.handleToolCallResult)
	})
}

func (h *Handler) toolCallScope(w http.ResponseWriter, r *http.Request, sandbox bool) (db.SandboxToolCallScope, bool) {
	var claims SessionCredentialClaims
	var err error
	if sandbox {
		if callUUID := chi.URLParam(r, "call_uuid"); callUUID != "" {
			if _, err := uuid.Parse(callUUID); err != nil {
				h.errorAdapter.Write(w, r, toolCallInputError(err))
				return db.SandboxToolCallScope{}, false
			}
		}
		claims, err = h.service.authenticateSandboxRuntime(r.Context(), auth.ExtractAPIKey(r), "")
		if err != nil {
			h.errorAdapter.Write(w, r, toolCallAuthenticationError(err))
			return db.SandboxToolCallScope{}, false
		}
	} else {
		var ok bool
		claims, ok = h.authorizeSessionIngressClaims(w, r, chi.URLParam(r, "code_session_id"))
		if !ok {
			return db.SandboxToolCallScope{}, false
		}
	}
	threadID, callID, err := toolCallPathParams(r)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallInputError(err))
		return db.SandboxToolCallScope{}, false
	}
	return db.SandboxToolCallScope{OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID, CodeSessionID: claims.SessionID, WorkerEpoch: claims.WorkerEpoch, SandboxUUID: claims.SandboxUUID, ThreadID: threadID, CallID: callID}, true
}

func toolCallPathParams(r *http.Request) (string, string, error) {
	threadID, callID := chi.URLParam(r, "thread_id"), chi.URLParam(r, "call_id")
	if r.URL.RawPath == "" {
		return threadID, callID, nil
	}
	threadID, err := url.PathUnescape(threadID)
	if err != nil {
		return "", "", err
	}
	callID, err = url.PathUnescape(callID)
	return threadID, callID, err
}

const toolCallQueueTimeout = 15 * time.Minute

func (h *Handler) handleToolCallSubmit(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.toolCallScope(w, r, false)
	if !ok {
		return
	}
	var request toolCallSubmission
	if err := decodeToolCallRequest(w, r, 1<<20, &request); err != nil {
		h.errorAdapter.Write(w, r, toolCallInputError(err))
		return
	}
	request.CallID, request.Tool = strings.TrimSpace(request.CallID), strings.TrimSpace(request.Tool)
	if request.CallID == "" || scope.ThreadID == "" || !json.Valid(request.Input) {
		h.errorAdapter.Write(w, r, toolCallInputError(nil))
		return
	}
	scope.CallID = request.CallID
	if _, err := h.db.GetSandboxToolCall(r.Context(), scope); err == nil {
		call, err := h.db.SubmitSandboxToolCall(r.Context(), db.SandboxToolCallSubmission{Scope: scope, Tool: request.Tool, Input: request.Input})
		if err == nil && !toolCallDone(call.State) {
			if ensureErr := h.ensureSandboxForPendingToolCall(r.Context(), scope, nil); ensureErr != nil {
				h.errorAdapter.Write(w, r, sandboxOperationError(ensureErr))
				return
			}
			h.notifyToolCall(call)
		} else if err == nil {
			h.notifyToolCall(call)
		}
		h.finishToolCall(w, r, call, err)
		return
	} else if !errors.Is(err, db.ErrNotFound) {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	session, found, err := h.db.GetScopedCodeSession(r.Context(), scope.OrganizationUUID, scope.WorkspaceUUID, scope.CodeSessionID)
	if err == nil && !found {
		err = db.ErrNotFound
	}
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	thread := scope.ThreadID
	if thread == "root" {
		thread = ""
	}
	policies, err := h.service.currentRuntimeToolPolicies(r.Context(), session, thread)
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	allowed := map[string]bool{"bash": true, "read": true, "write": true, "edit": true, "grep": true, "glob": true}
	policy, known := policies[request.Tool]
	if !allowed[request.Tool] || (policies != nil && (!known || policy == string(resolvedToolPermissionDeny))) {
		h.errorAdapter.Write(w, r, sandboxToolDenied())
		return
	}
	if _, err := h.ensureSessionSandboxWithResult(r.Context(), session, true); err != nil {
		h.errorAdapter.Write(w, r, sandboxOperationError(err))
		return
	}
	timeout := request.TimeoutMS
	if timeout <= 0 {
		timeout = 180000
	}
	if timeout > 630000 {
		timeout = 630000
	}
	call, err := h.db.SubmitSandboxToolCall(r.Context(), db.SandboxToolCallSubmission{Scope: scope, Tool: request.Tool, Input: request.Input, QueueTimeout: toolCallQueueTimeout, Timeout: time.Duration(timeout) * time.Millisecond, Validate: func(ctx context.Context) (db.SandboxToolCallValidation, error) {
		failure, finalizer, state, err := h.prepareToolCallMemory(r.WithContext(ctx), session, request)
		return db.SandboxToolCallValidation{Failure: failure, Finalizer: finalizer, FinalizerState: state, FinalizeAfter: 30 * time.Second}, err
	}})
	if ensureErr := h.afterToolCallSubmit(r.Context(), scope, &session, call, err); ensureErr != nil {
		h.errorAdapter.Write(w, r, sandboxOperationError(ensureErr))
		return
	}
	h.finishToolCall(w, r, call, err)
}

func (h *Handler) afterToolCallSubmit(ctx context.Context, scope db.SandboxToolCallScope, session *db.CodeSession, call db.SandboxToolCall, submitErr error) error {
	if submitErr != nil {
		h.scheduleSandboxQuiesceForSession(context.WithoutCancel(ctx), scope, session)
		return nil
	}
	if !toolCallDone(call.State) {
		if ensureErr := h.ensureSandboxForPendingToolCall(ctx, scope, session); ensureErr != nil {
			return ensureErr
		}
	} else {
		h.scheduleSandboxQuiesceForSession(context.WithoutCancel(ctx), scope, session)
	}
	h.notifyToolCall(call)
	return nil
}

func (h *Handler) finishToolCall(w http.ResponseWriter, r *http.Request, call db.SandboxToolCall, err error) {
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallOperationError(err))
		return
	}
	if toolCallDone(call.State) {
		if err := h.restoreToolCallResult(r.Context(), &call); err != nil {
			h.errorAdapter.Write(w, r, toolCallOperationError(err))
			return
		}
	}
	status := http.StatusOK
	if r.Method == http.MethodPost && chi.URLParam(r, "thread_id") != "" && chi.URLParam(r, "call_id") == "" {
		status = http.StatusAccepted
	}
	writeToolCallJSON(w, status, toolCallReply(call))
}

func toolCallWait(r *http.Request, name string) time.Duration {
	ms, _ := strconv.Atoi(r.URL.Query().Get(name))
	if ms < 0 {
		ms = 0
	}
	if ms > 25000 {
		ms = 25000
	}
	return time.Duration(ms) * time.Millisecond
}

func (h *Handler) handleToolCallWait(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.toolCallScope(w, r, false)
	if !ok {
		return
	}
	call, err := h.db.GetSandboxToolCall(r.Context(), scope)
	if err != nil {
		h.finishToolCall(w, r, call, err)
		return
	}
	streamCtx, stopStream := httpapi.StreamContext(r.Context())
	defer stopStream()
	next, closeWait, _ := h.toolCallWake(streamCtx, toolCallWakeOptions{
		subject: "oma.tc." + call.UUID + ".done",
		wait:    toolCallWait(r, "wait_ms"),
	})
	defer closeWait()
	for {
		call, err = h.db.GetSandboxToolCall(r.Context(), scope)
		if err != nil || toolCallDone(call.State) {
			h.finishToolCall(w, r, call, err)
			return
		}
		if !next(0) {
			if r.Context().Err() != nil {
				return
			}
			call, err = h.db.GetSandboxToolCall(r.Context(), scope)
			h.finishToolCall(w, r, call, err)
			return
		}
	}
}

func (h *Handler) handleToolCallCancel(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.toolCallScope(w, r, false)
	if !ok {
		return
	}
	call, err := h.db.CancelSandboxToolCall(r.Context(), scope)
	if err == nil {
		h.notifyToolCall(call)
		h.handleTerminalToolCall(context.WithoutCancel(r.Context()), call, scope)
	}
	h.finishToolCall(w, r, call, err)
}

func (h *Handler) authenticateSandboxClaim(ctx context.Context, token string) (SessionCredentialClaims, db.SandboxClaimAuthResult, error) {
	if h.authSandboxClaim != nil {
		return h.authSandboxClaim(ctx, token)
	}
	return h.service.authenticateSandboxClaim(ctx, token)
}

func (h *Handler) claimSandboxToolCalls(ctx context.Context, scope db.SandboxToolCallScope, maxCalls int) ([]db.SandboxToolCall, error) {
	if h.claimToolCalls != nil {
		return h.claimToolCalls(ctx, scope, maxCalls)
	}
	return h.db.ClaimSandboxToolCalls(ctx, scope, maxCalls)
}

func (h *Handler) touchSandboxToolCallReady(ctx context.Context, scope db.SandboxToolCallScope) error {
	if h.touchToolCallReady != nil {
		return h.touchToolCallReady(ctx, scope)
	}
	if h.db == nil {
		return nil
	}
	return h.db.TouchSandboxToolCallReady(ctx, scope)
}

func (h *Handler) handleToolCallClaims(w http.ResponseWriter, r *http.Request) {
	claims, authResult, err := h.authenticateSandboxClaim(r.Context(), auth.ExtractAPIKey(r))
	if err != nil {
		h.errorAdapter.Write(w, r, toolCallAuthenticationError(err))
		return
	}
	writeEmptyCalls := func() {
		writeToolCallJSON(w, http.StatusOK, struct {
			Calls []toolCallResponse `json:"calls"`
		}{Calls: []toolCallResponse{}})
	}
	if authResult.SandboxState == "paused" {
		writeEmptyCalls()
		return
	}
	scope := db.SandboxToolCallScope{
		OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID,
		CodeSessionID: claims.SessionID, WorkerEpoch: claims.WorkerEpoch, SandboxUUID: claims.SandboxUUID,
	}
	maxCalls := 1
	if value := r.URL.Query().Get("max"); value != "" {
		maxCalls, err = strconv.Atoi(value)
		if err != nil || maxCalls < 0 {
			h.errorAdapter.Write(w, r, toolCallInputError(err))
			return
		}
	}
	maxCalls = min(maxCalls, 7)
	streamCtx, stopStream := httpapi.StreamContext(r.Context())
	defer stopStream()
	var abortSubject string
	if scope.SandboxUUID != "" {
		abortSubject = "oma.sbx." + scope.SandboxUUID + ".paused"
	}
	wait := toolCallWait(r, "block_ms")
	wantSkipInitialClaim := authResult.SandboxState == "creating" && h.toolCallNotifications != nil && wait > 0
	var initialCheck time.Duration
	if wantSkipInitialClaim {
		initialCheck = 200 * time.Millisecond
	}
	var onSubscribed func(bool)
	if authResult.SandboxState == "creating" {
		onSubscribed = func(subscribed bool) {
			if subscribed && h.notifySandboxToolCallReady(scope.SandboxUUID) {
				h.scheduleDelayedToolCallReadyTouch(scope)
				return
			}
			_ = h.touchSandboxToolCallReady(r.Context(), scope)
		}
	}
	next, closeWait, subscribed := h.toolCallWakeAbortable(streamCtx, toolCallWakeOptions{
		subject:      "oma.cs." + authResult.CodeSessionUUID + ".calls",
		abortSubject: abortSubject,
		wait:         wait,
		initialCheck: initialCheck,
		fallbackPoll: h.toolCallFallbackPollInterval(),
		onSubscribed: onSubscribed,
	})
	defer closeWait()
	skipInitialClaim := wantSkipInitialClaim && subscribed
	expired := false
	preparingAttempt := 0
	for {
		if skipInitialClaim {
			skipInitialClaim = false
			woke, aborted := next(0)
			if aborted {
				writeEmptyCalls()
				return
			}
			expired = !woke
			if r.Context().Err() != nil {
				return
			}
			continue
		}
		calls, err := h.claimSandboxToolCalls(r.Context(), scope, maxCalls)
		var recheck time.Duration
		paused := errors.Is(err, db.ErrToolCallSandboxPaused)
		if errors.Is(err, db.ErrToolCallSandboxPreparing) || paused {
			err = nil
			if !paused {
				recheck = h.toolCallPreparingRecheckDelay(preparingAttempt)
				preparingAttempt++
			}
		} else {
			preparingAttempt = 0
		}
		if err != nil {
			h.errorAdapter.Write(w, r, toolCallOperationError(err))
			return
		}
		if !paused {
			h.notifySandboxToolCallReady(scope.SandboxUUID)
		}
		if len(calls) > 0 || expired || paused {
			reply := struct {
				Calls []toolCallResponse `json:"calls"`
			}{Calls: make([]toolCallResponse, 0, len(calls))}
			for _, call := range calls {
				item := toolCallReply(call)
				item.Input = sandboxDispatchInput(call)
				reply.Calls = append(reply.Calls, item)
			}
			writeToolCallJSON(w, http.StatusOK, reply)
			return
		}
		woke, aborted := next(recheck)
		if aborted {
			writeEmptyCalls()
			return
		}
		expired = !woke
		if r.Context().Err() != nil {
			return
		}
	}
}

func (h *Handler) handleToolCallEvent(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.toolCallScope(w, r, true)
	if !ok {
		return
	}
	var event struct {
		Attempt int    `json:"attempt"`
		Event   string `json:"event"`
	}
	if decodeToolCallRequest(w, r, 4096, &event) != nil || (event.Event != "started" && event.Event != "heartbeat" && event.Event != "reject") {
		h.errorAdapter.Write(w, r, toolCallInputError(nil))
		return
	}
	call, err := h.db.ReportSandboxToolCall(r.Context(), db.SandboxToolCallReport{Scope: scope, CallUUID: chi.URLParam(r, "call_uuid"), Attempt: event.Attempt, Event: event.Event})
	if err == nil {
		h.afterToolCallEvent(r.Context(), scope, event.Event, event.Attempt, call)
	}
	h.finishToolCall(w, r, call, err)
}

func (h *Handler) afterToolCallEvent(ctx context.Context, scope db.SandboxToolCallScope, event string, attempt int, call db.SandboxToolCall) {
	h.notifyToolCall(call)
	if toolCallDone(call.State) {
		h.handleTerminalToolCall(context.WithoutCancel(ctx), call, scope)
		return
	}
	if toolCallAllowsSandboxRenewal(event, attempt, scope.SandboxUUID, call) {
		h.extendSandboxForToolCall(ctx, scope)
	}
}

func toolCallAllowsSandboxRenewal(event string, attempt int, sandboxUUID string, call db.SandboxToolCall) bool {
	if event != "started" && event != "heartbeat" {
		return false
	}
	if call.State != "running" && call.State != "cancel_requested" {
		return false
	}
	return call.Attempt == attempt && call.SandboxUUID != nil && *call.SandboxUUID == sandboxUUID
}

func decodeToolCallRequest(w http.ResponseWriter, r *http.Request, limit int64, value any) error {
	if r.ContentLength > limit {
		return &http.MaxBytesError{Limit: limit}
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := decoder.Decode(value); err != nil {
		return err
	}
	var trailing json.RawMessage
	err := decoder.Decode(&trailing)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errToolCallTrailingData
}
