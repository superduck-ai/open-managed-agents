package vaults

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

type consoleVaultLister interface {
	ListVaultsPage(context.Context, db.ListVaultsPageParams) ([]db.Vault, bool, error)
}

func (h *Handler) ConsoleList() http.HandlerFunc {
	return h.consoleList(h.db)
}

func (h *Handler) consoleList(store consoleVaultLister) http.HandlerFunc {
	wrap := httpapi.NewErrorAdapter(h.logger).Wrap
	return wrap(func(w http.ResponseWriter, r *http.Request) error {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			return missingAPIKey()
		}
		if principal.CredentialType != auth.CredentialTypePlatformSession || principal.WorkspaceUUID == "" {
			return consoleSessionRequired()
		}
		search := strings.TrimSpace(r.URL.Query().Get("search"))
		if utf8.RuneCountInString(search) > maxConsoleSearchLength {
			return invalidRequest(searchTooLong())
		}
		return h.writeVaultPage(w, r, store, principal.WorkspaceUUID, search)
	})
}
