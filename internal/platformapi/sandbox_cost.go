package platformapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sandboxCostReporter interface {
	SandboxCostReport(ctx context.Context, query db.SandboxCostQuery) (db.SandboxCostReport, error)
}

func RegisterOrganizationSandboxCostRoutes(r chi.Router, database *db.DB, enabled bool) {
	r.Get("/sandbox_cost", handleSandboxCost(database, enabled))
}

func handleSandboxCost(reporter sandboxCostReporter, enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := costReportOrgUUID(w, r)
		if !ok {
			return
		}
		values := r.URL.Query()
		starting, ending, err := costReportDates(values)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sandbox cost query"})
			return
		}
		if !enabled {
			writeJSON(w, http.StatusOK, map[string]any{"configured": false, "synced_at": nil, "totals": []any{}, "daily": []any{}, "groups": []any{}})
			return
		}
		groupBy := values.Get("group_by")
		if groupBy == "" {
			groupBy = db.SandboxCostGroupWorkspace
		}
		report, err := reporter.SandboxCostReport(r.Context(), db.SandboxCostQuery{
			OrganizationUUID:    orgUUID,
			WorkspaceExternalID: values.Get("workspace_id"),
			GroupBy:             groupBy,
			StartingAt:          starting,
			EndingBefore:        ending,
		})
		if errors.Is(err, db.ErrInvalidState) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sandbox cost query"})
			return
		}
		if err != nil {
			internalError(w, "sandbox cost is unavailable")
			return
		}
		writeJSON(w, http.StatusOK, sandboxCostResponse(report))
	}
}

type sandboxCostAmountResponse struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
}

type sandboxCostGroupResponse struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
}

type sandboxCostDayResponse struct {
	Date        string                     `json:"date"`
	Currency    string                     `json:"currency"`
	Amount      string                     `json:"amount"`
	Provisional bool                       `json:"provisional"`
	Groups      []sandboxCostGroupResponse `json:"groups"`
}

type sandboxCostReportResponse struct {
	Configured bool                        `json:"configured"`
	SyncedAt   *string                     `json:"synced_at"`
	Totals     []sandboxCostAmountResponse `json:"totals"`
	Daily      []sandboxCostDayResponse    `json:"daily"`
	Groups     []sandboxCostGroupResponse  `json:"groups"`
}

func sandboxCostResponse(report db.SandboxCostReport) sandboxCostReportResponse {
	response := sandboxCostReportResponse{
		Configured: true,
		Totals:     make([]sandboxCostAmountResponse, 0, len(report.Totals)),
		Daily:      make([]sandboxCostDayResponse, 0, len(report.Daily)),
		Groups:     sandboxCostGroups(report.Groups),
	}
	if report.SyncedAt != nil {
		syncedAt := report.SyncedAt.UTC().Format(time.RFC3339)
		response.SyncedAt = &syncedAt
	}
	for _, total := range report.Totals {
		response.Totals = append(response.Totals, sandboxCostAmountResponse{Currency: total.Currency, Amount: total.Amount})
	}
	for _, day := range report.Daily {
		response.Daily = append(response.Daily, sandboxCostDayResponse{
			Date: day.Date, Currency: day.Currency, Amount: day.Amount, Provisional: day.Provisional, Groups: sandboxCostGroups(day.Groups),
		})
	}
	return response
}

func sandboxCostGroups(groups []db.SandboxCostGroup) []sandboxCostGroupResponse {
	response := make([]sandboxCostGroupResponse, 0, len(groups))
	for _, group := range groups {
		response = append(response, sandboxCostGroupResponse(group))
	}
	return response
}
