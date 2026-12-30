package workbench

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func (h *workbenchHandler) authorizeWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
		promptID := strings.TrimSpace(chi.URLParam(r, "promptUuid"))
		if workspaceID == "" && promptID == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !visibleWorkbenchOrg(w, r) {
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		if workspaceID == "" {
			workspaceID = "default"
		}
		resolver := workspaceaccess.New(h.workspaceAccess)
		var (
			targetWorkspace db.AdminWorkspace
			targetAccess    auth.WorkspaceAccess
			hasTarget       bool
		)
		if promptID == "" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
			var err error
			targetWorkspace, targetAccess, err = resolver.ResolvePrincipal(r.Context(), principal, workspaceID)
			if err != nil {
				writeWorkbenchWorkspaceError(w, r, err)
				return
			}
			hasTarget = true
			promptID = workbenchDefaultPromptID
		}
		resolvedByRecordUUID := false
		if promptID != "" && h.store != nil {
			record, err := h.store.GetWorkbenchPrompt(r.Context(), workbenchOrgUUID(r), promptID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				writeWorkbenchWorkspaceError(w, r, err)
				return
			}
			if record != nil {
				workspaceID = record.WorkspaceUUID
				resolvedByRecordUUID = true
			}
		}
		workspace, access := targetWorkspace, targetAccess
		if !hasTarget || workspaceID != targetWorkspace.UUID {
			var (
				resolvedWorkspace db.AdminWorkspace
				resolvedAccess    auth.WorkspaceAccess
				err               error
			)
			if resolvedByRecordUUID {
				resolvedWorkspace, resolvedAccess, err = resolver.ResolvePrincipalByUUID(r.Context(), principal, workspaceID)
			} else {
				resolvedWorkspace, resolvedAccess, err = resolver.ResolvePrincipal(r.Context(), principal, workspaceID)
			}
			if err != nil {
				writeWorkbenchWorkspaceError(w, r, err)
				return
			}
			if !hasTarget {
				workspace = resolvedWorkspace
				access = resolvedAccess
			}
		}
		principal.WorkspaceUUID = workspace.UUID
		principal.WorkspaceExternalID = workspace.ExternalID
		principal.WorkspaceIsDefault = workspace.IsDefault
		principal.WorkspaceAccess = access
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func (h *workbenchHandler) promptInCurrentWorkspace(r *http.Request, promptID string) bool {
	record, stored := h.storedPromptRecord(r, promptID)
	if !stored {
		return true
	}
	principal, ok := auth.PrincipalFromContext(r.Context())
	return ok && record.WorkspaceUUID == principal.WorkspaceUUID
}
