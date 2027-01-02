package workbench

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func (h *workbenchHandler) authorizeWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !visibleWorkbenchOrg(w, r) {
			return
		}
		if h.access == nil {
			next.ServeHTTP(w, r)
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		workspaceID, err := h.resolveTargetWorkspaceID(r, principal)
		if err != nil {
			writeWorkbenchWorkspaceError(w, r, err)
			return
		}
		workspace, access, err := workspaceaccess.New(h.access).ResolvePrincipal(r.Context(), principal, workspaceID)
		if err != nil {
			writeWorkbenchWorkspaceError(w, r, err)
			return
		}
		principal.WorkspaceUUID = workspace.UUID
		principal.WorkspaceExternalID = workspace.ExternalID
		principal.WorkspaceAccess = access
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func (h *workbenchHandler) resolveTargetWorkspaceID(r *http.Request, principal auth.Principal) (string, error) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	promptID := strings.TrimSpace(chi.URLParam(r, "promptUuid"))
	revisionID := strings.TrimSpace(chi.URLParam(r, "revisionUuid"))
	evaluationID := strings.TrimSpace(chi.URLParam(r, "evaluationUuid"))
	if evaluationID != "" {
		return h.resolveEvaluationWorkspaceID(r, evaluationID)
	}
	if promptID != "" {
		return h.resolvePromptWorkspaceID(r, principal, promptID)
	}
	if revisionID != "" {
		return h.resolveRevisionWorkspaceID(r, principal, revisionID)
	}
	if workspaceID != "" {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
			if _, _, err := workspaceaccess.New(h.access).ResolvePrincipal(r.Context(), principal, workspaceID); err != nil {
				return "", err
			}
			return h.resolvePromptWorkspaceID(r, principal, workbenchDefaultPromptID)
		}
		return workspaceID, nil
	}
	return resolveRequestWorkspaceID(r, principal)
}

func (h *workbenchHandler) resolvePromptWorkspaceID(r *http.Request, principal auth.Principal, promptID string) (string, error) {
	fallback := firstNonEmpty(principal.WorkspaceUUID, "default")
	if h.store == nil {
		return fallback, nil
	}
	record, err := h.store.GetWorkbenchPrompt(r.Context(), workbenchOrgUUID(r), promptID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if record != nil && strings.TrimSpace(record.WorkspaceUUID) != "" {
		return record.WorkspaceUUID, nil
	}
	return fallback, nil
}

func (h *workbenchHandler) resolveRevisionWorkspaceID(r *http.Request, principal auth.Principal, revisionID string) (string, error) {
	if h.store == nil {
		return "", workspaceaccess.ErrDenied
	}
	workspaceUUID, err := h.store.GetWorkbenchRevisionWorkspaceUUID(r.Context(), workbenchOrgUUID(r), revisionID)
	if err == nil && strings.TrimSpace(workspaceUUID) != "" {
		return workspaceUUID, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if revisionID == workbenchDefaultRevisionID {
		return h.resolvePromptWorkspaceID(r, principal, workbenchDefaultPromptID)
	}
	return "", workspaceaccess.ErrDenied
}

func (h *workbenchHandler) resolveEvaluationWorkspaceID(r *http.Request, evaluationID string) (string, error) {
	if h.store == nil {
		return "", workspaceaccess.ErrDenied
	}
	workspaceUUID, err := h.store.GetWorkbenchEvaluationWorkspaceUUID(r.Context(), workbenchOrgUUID(r), evaluationID)
	if err == nil && strings.TrimSpace(workspaceUUID) != "" {
		return workspaceUUID, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	return "", workspaceaccess.ErrDenied
}

func resolveRequestWorkspaceID(r *http.Request, principal auth.Principal) (string, error) {
	headerID := strings.TrimSpace(r.Header.Get("X-Workspace-ID"))
	queryID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	if headerID != "" && queryID != "" && headerID != queryID {
		return "", workspaceaccess.ErrDenied
	}
	return firstNonEmpty(headerID, queryID, principal.WorkspaceUUID, "default"), nil
}

func workbenchWorkspaceUUID(r *http.Request) string {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		return ""
	}
	return strings.TrimSpace(principal.WorkspaceUUID)
}

func (h *workbenchHandler) promptInCurrentWorkspace(r *http.Request, promptID string) bool {
	record, stored := h.storedPromptRecord(r, promptID)
	if !stored {
		return true
	}
	principal, ok := auth.PrincipalFromContext(r.Context())
	return ok && record.WorkspaceUUID == principal.WorkspaceUUID
}
