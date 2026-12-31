package api

import (
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/platformapi"
)

func (s *Server) consoleWorkspaceScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope, ok := platformapi.ResolveConsoleWorkspaceRequest(w, r, s.db)
		if !ok {
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		if principal.OrganizationUUID != scope.OrganizationUUID || !scope.WorkspaceAccess.UseResources() {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed"))
			return
		}
		principal.WorkspaceUUID = scope.WorkspaceUUID
		principal.WorkspaceExternalID = scope.WorkspaceExternalID
		principal.WorkspaceIsDefault = scope.WorkspaceIsDefault
		principal.WorkspaceAccess = scope.WorkspaceAccess
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}
