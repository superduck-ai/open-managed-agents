package sessions

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

type contextUsage struct {
	Used          *uint64 `json:"used"`
	Capacity      uint64  `json:"capacity"`
	SystemTokens  *uint64 `json:"system_tokens"`
	ToolsTokens   *uint64 `json:"tools_tokens"`
	MessageTokens *uint64 `json:"message_tokens"`
}

type contextMetadata struct {
	Usage *contextUsage `json:"oma_context_usage"`
}

func consoleContextUsage(raw json.RawMessage) *contextUsage {
	var metadata contextMetadata
	if json.Unmarshal(raw, &metadata) != nil || metadata.Usage == nil {
		return nil
	}
	usage := metadata.Usage
	const maxSafeInteger = 1<<53 - 1
	if usage.Capacity == 0 || usage.Capacity > maxSafeInteger {
		return nil
	}
	for _, count := range []*uint64{usage.Used, usage.SystemTokens, usage.ToolsTokens, usage.MessageTokens} {
		if count == nil || *count > maxSafeInteger {
			return nil
		}
	}
	return usage
}

func (h *Handler) ConsoleRoutes() http.Handler {
	router := chi.NewRouter()
	router.NotFound(h.errorAdapter.Wrap(h.notFound))
	router.MethodNotAllowed(h.errorAdapter.Wrap(h.notFound))
	router.Get("/", h.errorAdapter.Wrap(h.consoleList))
	router.Get("/{session_id}/context", h.ConsoleContext())
	return router
}

func (h *Handler) ConsoleContext() http.HandlerFunc {
	return h.errorAdapter.Wrap(func(w http.ResponseWriter, r *http.Request) error {
		session, err := h.authorizeSession(r, chi.URLParam(r, "session_id"), sessionAccessRead)
		if err != nil {
			return err
		}
		code, err := h.db.GetCodeSessionBySessionExternalID(r.Context(), session.WorkspaceUUID, session.ExternalID)
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return mapSessionLoadError(err, session.ExternalID)
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, consoleContextUsage(code.WorkerExternalMetadata))
		return nil
	})
}
