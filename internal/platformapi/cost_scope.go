package platformapi

import (
	"context"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type costWorkspaceStore interface {
	ListConsoleWorkspaces(ctx context.Context, orgUUID string, includeArchived bool) ([]ConsoleWorkspace, error)
	ListUserWorkspaceRoles(ctx context.Context, organizationUUID, userUUID string) ([]db.WorkspaceRoleFact, error)
}

type costReportScope struct {
	organizationUUID string
	workspaceUUID    string
}

func resolveCostReportScope(w http.ResponseWriter, r *http.Request, store costWorkspaceStore) (costReportScope, bool) {
	orgUUID, ok := visibleOrgUUID(w, r)
	if !ok {
		return costReportScope{}, false
	}
	requested := r.URL.Query().Get("workspace_id")
	if requested == "" {
		principal, allowed := auth.PrincipalFromContext(r.Context())
		if !allowed || !principal.WorkspaceAccess.ManageOrganization() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "organization administrator required"})
			return costReportScope{}, false
		}
		return costReportScope{organizationUUID: orgUUID}, true
	}
	workspaces, err := store.ListConsoleWorkspaces(r.Context(), orgUUID, true)
	if err != nil {
		internalError(w, "failed to load cost workspaces")
		return costReportScope{}, false
	}
	workspaces, err = accessibleConsoleWorkspaces(r, store, workspaces)
	if err != nil {
		workspaceAccessDenied(w)
		return costReportScope{}, false
	}
	for _, workspace := range workspaces {
		if requested == workspace.UUID || requested == workspace.ExternalID || (requested == "default" && workspace.IsDefault) {
			return costReportScope{organizationUUID: orgUUID, workspaceUUID: workspace.UUID}, true
		}
	}
	workspaceAccessDenied(w)
	return costReportScope{}, false
}
