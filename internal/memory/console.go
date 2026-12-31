package memory

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

const maxConsoleSearchLength = 256

type consoleMemoryStoreLister interface {
	ListMemoryStoresPage(context.Context, db.ListMemoryStoresPageParams) ([]db.MemoryStore, bool, error)
}

func (h *Handler) ConsoleListStores() http.HandlerFunc {
	return h.consoleListStores(h.db)
}

func (h *Handler) consoleListStores(store consoleMemoryStoreLister) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			httpapi.WriteError(w, r, missingConsoleAuthError())
			return
		}
		if principal.CredentialType != auth.CredentialTypePlatformSession || principal.WorkspaceUUID == "" {
			httpapi.WriteError(w, r, consoleSessionRequiredError())
			return
		}
		search := strings.TrimSpace(r.URL.Query().Get("search"))
		if utf8.RuneCountInString(search) > maxConsoleSearchLength {
			writeBadRequest(w, r, errConsoleSearchTooLong)
			return
		}
		h.writeStorePage(w, r, store, principal.WorkspaceUUID, search, false)
	}
}
