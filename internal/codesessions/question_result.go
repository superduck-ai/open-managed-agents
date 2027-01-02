package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/agents"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

type workerQuestionStatusResponse struct {
	Status string `json:"status"`
}

type workerQuestionAnsweredResponse struct {
	Status           string                  `json:"status"`
	Content          []selfHostedToolContent `json:"content"`
	IsError          bool                    `json:"is_error"`
	InterruptedAfter bool                    `json:"interrupted_after"`
}

type questionAnchorPayload struct {
	Name string `json:"name"`
}

func (h *Handler) handleGetCodeSessionWorkerQuestionResult(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, err := h.sessionIngressClaims(r, codeSessionID)
	if err != nil {
		h.errorAdapter.Write(w, r, err)
		return
	}
	if claims.Role == "sandbox" || claims.WorkerEpoch <= 0 {
		h.errorAdapter.Write(w, r, sessionIngressTokenInvalid(nil))
		return
	}
	epoch, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("worker_epoch")), 10, 64)
	if err != nil || epoch <= 0 {
		h.errorAdapter.Write(w, r, invalidQuestionResultRequest("worker_epoch must be a positive integer"))
		return
	}
	callID := strings.TrimSpace(r.URL.Query().Get("call_id"))
	if callID == "" {
		h.errorAdapter.Write(w, r, invalidQuestionResultRequest("call_id is required"))
		return
	}
	if claims.WorkerEpoch != epoch {
		h.writeWorkerEpochDBError(w, r, codeSessionID, db.ErrWorkerEpochMismatch, "Could not authorize code session worker epoch")
		return
	}
	response, err := h.service.GetWorkerQuestionResult(r.Context(), claims, epoch, callID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrWorkerEpochMismatch) || errors.Is(err, db.ErrInvalidState) {
			h.writeWorkerEpochDBError(w, r, codeSessionID, err, "Could not load question result")
			return
		}
		h.errorAdapter.Write(w, r, questionResultUnavailable(err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, http.StatusOK, response)
}

var loadCodeSessionQuestionResultState = (*db.DB).GetCodeSessionQuestionResultState

func (s *Service) GetWorkerQuestionResult(ctx context.Context, claims SessionCredentialClaims, workerEpoch int64, callID string) (any, error) {
	anchorExternalID := maevents.ToolUseEventID(claims.SessionID, callID, "")
	state, err := loadCodeSessionQuestionResultState(
		s.db,
		ctx,
		claims.OrganizationUUID,
		claims.WorkspaceUUID,
		claims.SessionID,
		claims.PublicSessionID,
		workerEpoch,
		anchorExternalID,
	)
	if err != nil {
		return nil, err
	}
	if state.Anchor == nil || state.Anchor.EventType != "agent.custom_tool_use" {
		return workerQuestionStatusResponse{Status: "not_requested"}, nil
	}
	restoredAnchor, err := s.eventPayloads.RestorePublic(ctx, *state.Anchor)
	if err != nil {
		return nil, err
	}
	var anchor questionAnchorPayload
	if err := json.Unmarshal(restoredAnchor.Payload, &anchor); err != nil {
		return nil, err
	}
	if !isRecoverableCustomToolName(anchor.Name) {
		return workerQuestionStatusResponse{Status: "not_requested"}, nil
	}
	if state.Answer != nil {
		restoredAnswer, err := s.eventPayloads.RestorePublic(ctx, *state.Answer)
		if err != nil {
			return nil, err
		}
		var answer userCustomToolResultPayload
		if err := json.Unmarshal(restoredAnswer.Payload, &answer); err != nil {
			return nil, err
		}
		content := normalizeCustomToolResultContent(anchor.Name, answer.Content, answer.IsError)
		return workerQuestionAnsweredResponse{
			Status:           "answered",
			Content:          content,
			IsError:          answer.IsError,
			InterruptedAfter: state.InterruptedAfterAnchor,
		}, nil
	}
	if state.InterruptedAfterAnchor {
		return workerQuestionStatusResponse{Status: "interrupted"}, nil
	}
	if isPendingCustomToolResult(state.CodeSession.WorkerExternalMetadata, claims.SessionID, state.PrimaryThreadID, anchorExternalID, callID) {
		return workerQuestionStatusResponse{Status: "pending"}, nil
	}
	return workerQuestionStatusResponse{Status: "interrupted"}, nil
}

func isRecoverableCustomToolName(toolName string) bool {
	return toolName == "AskUserQuestion" || agents.ValidateCustomToolName(toolName) == nil
}

func isPendingCustomToolResult(raw json.RawMessage, codeSessionID, primaryThreadID, anchorExternalID, callID string) bool {
	request, err := toolPermissionRequestFromMetadata(raw, codeSessionID, anchorExternalID)
	if err != nil {
		return false
	}
	if request.PublicEventID != anchorExternalID || request.ToolUseID != callID || request.EventType != "agent.custom_tool_use" {
		return false
	}
	if managedAgentToolName(request.ToolName) != "ask_user_question" && agents.ValidateCustomToolName(request.ToolName) != nil {
		return false
	}
	return request.SessionThreadID == "" || request.SessionThreadID == primaryThreadID
}
