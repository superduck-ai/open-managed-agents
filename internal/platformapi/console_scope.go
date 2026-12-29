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
	Access              auth.WorkspaceAccess
}

func ResolveConsoleWorkspaceRequest(w http.ResponseWriter, r *http.Request, store OrganizationStore) (ConsoleWorkspaceRequestScope, bool) {
	orgUUID, ok := visibleOrgUUID(w, r)
	if !ok {
		return ConsoleWorkspaceRequestScope{}, false
	}
	scope, externalID, access, ok := resolveConsoleWorkspaceScope(w, r, store, orgUUID)
	if !ok {
		return ConsoleWorkspaceRequestScope{}, false
	}
	return ConsoleWorkspaceRequestScope{
		OrganizationUUID:    orgUUID,
		WorkspaceUUID:       scope.UUID,
		WorkspaceID:         scope.DisplayID,
		WorkspaceExternalID: externalID,
		Access:              access,
	}, true
}
