package platformapi

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type runtimeCostStore interface {
	costWorkspaceStore
	RuntimeUSDPerHour() *big.Rat
	RuntimeCost(ctx context.Context, query db.RuntimeCostQuery) (db.RuntimeCost, error)
}

func RegisterOrganizationRuntimeCostRoutes(r chi.Router, database *db.DB) {
	r.Get("/runtime_cost", handleRuntimeCost(database))
}

func handleRuntimeCost(database runtimeCostStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := resolveCostReportScope(w, r, database)
		if !ok {
			return
		}
		query, err := runtimeCostQuery(r, scope)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid runtime cost query"})
			return
		}
		query.USDPerHour = database.RuntimeUSDPerHour()
		if query.USDPerHour == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"configured":       false,
				"currency":         "USD",
				"total":            "0.00",
				"daily":            []any{},
				"groups":           []any{},
				"models":           []string{},
				"service_accounts": []any{},
			})
			return
		}
		result, err := database.RuntimeCost(r.Context(), query)
		if errors.Is(err, db.ErrInvalidState) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid runtime cost query"})
			return
		}
		if err != nil {
			internalError(w, "runtime cost is unavailable")
			return
		}
		writeJSON(w, http.StatusOK, runtimeCostResponse(result))
	}
}

func runtimeCostQuery(r *http.Request, scope costReportScope) (db.RuntimeCostQuery, error) {
	values := r.URL.Query()
	starting, ending, err := costReportDates(values)
	if err != nil {
		return db.RuntimeCostQuery{}, err
	}
	return db.RuntimeCostQuery{
		OrganizationUUID: scope.organizationUUID,
		WorkspaceUUID:    scope.workspaceUUID,
		Model:            values.Get("model"),
		ServiceAccountID: values.Get("service_account_id"),
		GroupBy:          values.Get("group_by"),
		StartingAt:       starting,
		EndingBefore:     ending,
	}, nil
}

func costReportDates(values url.Values) (time.Time, time.Time, error) {
	starting, err := time.Parse("2006-01-02", values.Get("starting_on"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	ending, err := time.Parse("2006-01-02", values.Get("ending_before"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return starting.UTC(), ending.UTC(), nil
}

func runtimeCostResponse(result db.RuntimeCost) map[string]any {
	daily := make([]map[string]any, 0, len(result.Daily))
	for _, day := range result.Daily {
		daily = append(daily, map[string]any{
			"date":   day.Date,
			"amount": day.Amount,
			"groups": runtimeCostGroupResponse(day.Groups),
		})
	}
	return map[string]any{
		"configured":       true,
		"currency":         result.Currency,
		"total":            result.Total,
		"daily":            daily,
		"groups":           runtimeCostGroupResponse(result.Groups),
		"models":           result.Models,
		"service_accounts": result.ServiceAccounts,
	}
}

func runtimeCostGroupResponse(groups []db.RuntimeCostGroup) []map[string]any {
	response := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		response = append(response, map[string]any{"id": group.ID, "label": group.Label, "amount": group.Amount})
	}
	return response
}
