package platformapi

import (
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
)

type ConsoleWorkspaceRequestScope struct {
	OrganizationUUID    string
	WorkspaceUUID       string
	WorkspaceID         string
	WorkspaceExternalID string
	WorkspaceIsDefault  bool
	WorkspaceAccess     auth.WorkspaceAccess
}

func ResolveConsoleWorkspaceRequest(w http.ResponseWriter, r *http.Request, store OrganizationStore) (ConsoleWorkspaceRequestScope, bool) {
	orgUUID, ok := visibleOrgUUID(w, r)
	if !ok {
		return ConsoleWorkspaceRequestScope{}, false
	}
	lister, _ := store.(consoleWorkspaceLister)
	resolved, ok := resolveConsoleWorkspaceFromRequest(w, r, lister, orgUUID)
	if !ok {
		return ConsoleWorkspaceRequestScope{}, false
	}
	return ConsoleWorkspaceRequestScope{
		OrganizationUUID:    orgUUID,
		WorkspaceUUID:       resolved.scope.UUID,
		WorkspaceID:         resolved.scope.DisplayID,
		WorkspaceExternalID: resolved.externalID,
		WorkspaceIsDefault:  resolved.isDefault,
		WorkspaceAccess:     resolved.access,
	}, true
}
