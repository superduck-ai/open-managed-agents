package memory

import (
	"errors"
	"net/http"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

var errInvalidMemoryDepth = errors.New("depth must be 0 or 1")
var errUnalignedMemoryPrefix = errors.New("path_prefix must end with /")
var errConsoleSearchTooLong = errors.New("search must be at most 256 characters")

func missingConsoleAuthError() *httpapi.Error {
	return httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Missing authentication")
}

func consoleSessionRequiredError() *httpapi.Error {
	return httpapi.NewError(http.StatusForbidden, "permission_error", "Console session required")
}
