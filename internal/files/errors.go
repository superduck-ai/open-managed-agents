package files

import (
	"errors"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

func invalidFilePageError() *httpapi.Error {
	return httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "Invalid page cursor")
}

func conflictingFilePageError() *httpapi.Error {
	return httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "page cannot be combined with after_id or before_id")
}

func platformFileWorkspaceError(err error) *httpapi.Error {
	if errors.Is(err, workspaceaccess.ErrDenied) {
		return httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace not allowed")
	}
	return httpapi.NewError(http.StatusInternalServerError, "api_error", "Workspace authorization failed")
}

func missingConsoleAuthError() *httpapi.Error {
	return httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Missing authentication")
}

func consoleSessionRequiredError() *httpapi.Error {
	return httpapi.NewError(http.StatusForbidden, "permission_error", "Console session required")
}

func invalidConsoleSearchError() *httpapi.Error {
	return httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "search must be at most 256 characters")
}

func invalidConsoleLimitError() *httpapi.Error {
	return httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "limit must be between 1 and 100")
}

func listConsoleFilesError() *httpapi.Error {
	return httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not list files")
}
