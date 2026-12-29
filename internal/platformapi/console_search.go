package platformapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	defaultConsoleSearchLimit = 10
	maxConsoleSearchLimit     = 25
)

type consoleWorkspaceSearcher interface {
	SearchConsoleWorkspaceResources(ctx context.Context, params db.ConsoleSearchParams) ([]db.ConsoleSearchResult, error)
}

type consoleSearchItemResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type consoleSearchResponse struct {
	Data []consoleSearchItemResponse `json:"data"`
}

func RegisterConsoleWorkspaceSearchRoutes(r chi.Router, store OrganizationStore) {
	r.Get("/workspaces/{workspaceId}/search", handleConsoleWorkspaceSearch(store))
}

func handleConsoleWorkspaceSearch(store OrganizationStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, ok := ResolveConsoleWorkspaceRequest(w, r, store)
		if !ok {
			return
		}
		searcher, ok := store.(consoleWorkspaceSearcher)
		if !ok {
			internalError(w, "failed to search workspace resources")
			return
		}
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		types, ok := parseConsoleSearchTypes(r.URL.Query().Get("types"))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "types contains an unsupported resource type",
			})
			return
		}
		limit, ok := parseConsoleSearchLimit(r.URL.Query().Get("limit"))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "limit must be a positive integer",
			})
			return
		}
		if query == "" && len(types) == 0 {
			writeJSON(w, http.StatusOK, consoleSearchResponse{Data: []consoleSearchItemResponse{}})
			return
		}
		results, err := searcher.SearchConsoleWorkspaceResources(r.Context(), db.ConsoleSearchParams{
			WorkspaceUUID: scope.WorkspaceUUID,
			Query:         query,
			Types:         types,
			PerTypeLimit:  limit,
		})
		if err != nil {
			internalError(w, "failed to search workspace resources")
			return
		}
		data := make([]consoleSearchItemResponse, 0, len(results))
		for _, item := range results {
			data = append(data, consoleSearchItemResponse{
				ID:   item.ID,
				Name: item.Name,
				Type: item.Type,
			})
		}
		writeJSON(w, http.StatusOK, consoleSearchResponse{Data: data})
	}
}

func parseConsoleSearchLimit(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultConsoleSearchLimit, true
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	if parsed > maxConsoleSearchLimit {
		return maxConsoleSearchLimit, true
	}
	return parsed, true
}

func parseConsoleSearchTypes(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, true
	}
	parts := strings.Split(trimmed, ",")
	types := make([]string, 0, len(parts))
	for _, part := range parts {
		kind := strings.TrimSpace(part)
		if kind == "" {
			continue
		}
		switch kind {
		case db.ConsoleSearchTypeAgents,
			db.ConsoleSearchTypeSessions,
			db.ConsoleSearchTypeDeployments,
			db.ConsoleSearchTypeEnvironments,
			db.ConsoleSearchTypeMemoryStores,
			db.ConsoleSearchTypeCredentialVaults,
			db.ConsoleSearchTypeMCPServers,
			db.ConsoleSearchTypeFiles,
			db.ConsoleSearchTypeSkills:
			types = append(types, kind)
		default:
			return nil, false
		}
	}
	return types, true
}
