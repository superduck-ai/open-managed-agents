package platformapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sandboxCostStore interface {
	costWorkspaceStore
	SandboxCostReport(ctx context.Context, query db.SandboxCostQuery) (db.SandboxCostReport, error)
}

type sandboxCostTotalResponse struct {
	Currency    string `json:"currency"`
	Amount      string `json:"amount"`
	Provisional bool   `json:"provisional"`
}

type sandboxCostDayResponse struct {
	Date string `json:"date"`
	sandboxCostTotalResponse
}

type sandboxCostReportResponse struct {
	Configured bool                       `json:"configured"`
	Totals     []sandboxCostTotalResponse `json:"totals"`
	Daily      []sandboxCostDayResponse   `json:"daily"`
}

func RegisterOrganizationSandboxCostRoutes(r chi.Router, database *db.DB, enabled bool) {
	r.Get("/sandbox_cost", handleSandboxCost(database, enabled))
}

func handleSandboxCost(store sandboxCostStore, enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := resolveCostReportScope(w, r, store)
		if !ok {
			return
		}
		starting, ending, err := costReportDates(r.URL.Query())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sandbox cost query"})
			return
		}
		if !enabled {
			writeJSON(w, http.StatusOK, sandboxCostResponse(false, db.SandboxCostReport{}))
			return
		}
		report, err := store.SandboxCostReport(r.Context(), db.SandboxCostQuery{
			OrganizationUUID: scope.organizationUUID,
			WorkspaceUUID:    scope.workspaceUUID,
			StartingAt:       starting,
			EndingBefore:     ending,
		})
		if errors.Is(err, db.ErrInvalidState) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sandbox cost query"})
			return
		}
		if err != nil {
			internalError(w, "sandbox cost is unavailable")
			return
		}
		writeJSON(w, http.StatusOK, sandboxCostResponse(true, report))
	}
}

func sandboxCostResponse(configured bool, report db.SandboxCostReport) sandboxCostReportResponse {
	response := sandboxCostReportResponse{
		Configured: configured,
		Totals:     make([]sandboxCostTotalResponse, 0, len(report.Totals)),
		Daily:      make([]sandboxCostDayResponse, 0, len(report.Daily)),
	}
	for _, total := range report.Totals {
		response.Totals = append(response.Totals, sandboxCostTotalResponse(total))
	}
	for _, day := range report.Daily {
		response.Daily = append(response.Daily, sandboxCostDayResponse{Date: day.Date, sandboxCostTotalResponse: sandboxCostTotalResponse(day.SandboxCostTotal)})
	}
	return response
}
