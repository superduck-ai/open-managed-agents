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
		if !scope.Access.UseResources() {
			httpapi.WriteError(w, r, httpapi.NewError(403, "permission_error", "Workspace not allowed"))
			return
		}
		principal.WorkspaceUUID = scope.WorkspaceUUID
		principal.WorkspaceExternalID = scope.WorkspaceExternalID
		principal.WorkspaceAccess = scope.Access
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}
