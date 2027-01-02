package platformapi

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"
)

type runtimeCostStore interface {
	workspaceaccess.Store
	RuntimeUSDPerHour() *big.Rat
	RuntimeCost(context.Context, db.RuntimeCostQuery) (db.RuntimeCost, error)
}

func RegisterOrganizationRuntimeCostRoutes(r chi.Router, database *db.DB) {
	r.Get("/runtime_cost", handleRuntimeCost(database))
}

func handleRuntimeCost(database *db.DB) http.HandlerFunc {
	var store runtimeCostStore
	if database != nil {
		store = database
	}
	return handleRuntimeCostWithStore(store)
}

func handleRuntimeCostWithStore(store runtimeCostStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		principal, allowed := auth.PrincipalFromContext(r.Context())
		if !allowed {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "workspace not allowed"})
			return
		}
		requestedWorkspaceID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
		workspaceExternalID, status, errMessage := authorizeRuntimeCostWorkspace(r.Context(), store, principal, orgUUID, requestedWorkspaceID)
		if status != http.StatusOK {
			writeJSON(w, status, map[string]string{"error": errMessage})
			return
		}
		query, err := runtimeCostQuery(r, orgUUID, workspaceExternalID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid runtime cost query"})
			return
		}
		if store == nil {
			internalError(w, "runtime cost is unavailable")
			return
		}
		query.USDPerHour = store.RuntimeUSDPerHour()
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
		result, err := store.RuntimeCost(r.Context(), query)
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

func authorizeRuntimeCostWorkspace(
	ctx context.Context,
	store runtimeCostStore,
	principal auth.Principal,
	orgUUID, requestedWorkspaceID string,
) (string, int, string) {
	if requestedWorkspaceID == "" {
		if !principal.WorkspaceAccess.ManageOrganization() {
			return "", http.StatusForbidden, "organization administrator required"
		}
		return "", http.StatusOK, ""
	}
	if store == nil {
		return "", http.StatusForbidden, "workspace not allowed"
	}
	if principal.WorkspaceAccess.ManageOrganization() {
		workspace, err := store.GetAdminWorkspace(ctx, orgUUID, requestedWorkspaceID)
		if errors.Is(err, db.ErrNotFound) {
			return "", http.StatusForbidden, "workspace not allowed"
		}
		if err != nil {
			return "", http.StatusInternalServerError, "runtime cost is unavailable"
		}
		if workspace.OrganizationUUID != orgUUID {
			return "", http.StatusForbidden, "workspace not allowed"
		}
		return workspace.ExternalID, http.StatusOK, ""
	}
	workspace, access, err := workspaceaccess.New(store).ResolvePrincipal(ctx, principal, requestedWorkspaceID)
	if errors.Is(err, workspaceaccess.ErrDenied) {
		return "", http.StatusForbidden, "workspace not allowed"
	}
	if err != nil {
		return "", http.StatusInternalServerError, "runtime cost is unavailable"
	}
	if workspace.OrganizationUUID != orgUUID || !access.UseResources() {
		return "", http.StatusForbidden, "workspace not allowed"
	}
	return workspace.ExternalID, http.StatusOK, ""
}

func runtimeCostQuery(r *http.Request, organizationUUID, workspaceExternalID string) (db.RuntimeCostQuery, error) {
	values := r.URL.Query()
	starting, err := time.Parse("2006-01-02", values.Get("starting_on"))
	if err != nil {
		return db.RuntimeCostQuery{}, err
	}
	ending, err := time.Parse("2006-01-02", values.Get("ending_before"))
	if err != nil {
		return db.RuntimeCostQuery{}, err
	}
	return db.RuntimeCostQuery{
		OrganizationUUID:    organizationUUID,
		WorkspaceExternalID: workspaceExternalID,
		Model:               values.Get("model"),
		ServiceAccountID:    values.Get("service_account_id"),
		GroupBy:             values.Get("group_by"),
		StartingAt:          starting.UTC(),
		EndingBefore:        ending.UTC(),
	}, nil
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
