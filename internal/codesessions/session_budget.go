package codesessions

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

const SessionBudgetHeader = "X-Oma-Session-Budget"

func (h *Handler) handleSessionBudget(w http.ResponseWriter, r *http.Request) {
	codeSessionID := chi.URLParam(r, "code_session_id")
	claims, ok := h.authorizeSessionIngressClaims(w, r, codeSessionID)
	if !ok {
		return
	}
	session, found, err := h.getSessionCore(r.Context(), claims.WorkspaceUUID, claims.PublicSessionID)
	if err != nil {
		h.writeIngressLoadError(w, r, mapCodeSessionLoadError(err, codeSessionID))
		return
	}
	if !found || session.ArchivedAt != nil || session.Status == "terminated" {
		h.errorAdapter.Write(w, r, codeSessionRouteNotFound())
		return
	}
	state := "available"
	if session.BudgetReachedAt != nil {
		state = "reached"
	}
	w.Header().Set(SessionBudgetHeader, state)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}
