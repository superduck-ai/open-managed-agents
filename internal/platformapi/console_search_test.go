package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type consoleSearchTestStore struct {
	consoleAPIKeyScopeStore
	results     []db.ConsoleSearchResult
	searchCalls int
	lastParams  db.ConsoleSearchParams
	searchErr   error
}

func (s *consoleSearchTestStore) SearchConsoleWorkspaceResources(_ context.Context, params db.ConsoleSearchParams) ([]db.ConsoleSearchResult, error) {
	s.searchCalls++
	s.lastParams = params
	if s.searchErr != nil {
		return nil, s.searchErr
	}
	return s.results, nil
}

func consoleSearchRequest(orgUUID, workspaceID, rawQuery string, principal *auth.Principal) *http.Request {
	target := "/api/console/organizations/" + orgUUID + "/workspaces/" + workspaceID + "/search"
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("orgUuid", orgUUID)
	routeCtx.URLParams.Add("workspaceId", workspaceID)
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	if principal != nil {
		ctx = auth.WithPrincipal(ctx, *principal)
	}
	return req.WithContext(ctx)
}

func TestConsoleWorkspaceSearchReturnsWorkspaceScopedResults(t *testing.T) {
	const (
		orgUUID       = "00000000-0000-4000-8000-000000000002"
		workspaceUUID = "00000000-0000-4000-8000-000000000001"
	)
	store := &consoleSearchTestStore{
		consoleAPIKeyScopeStore: consoleAPIKeyScopeStore{
			workspaces: []ConsoleWorkspace{{
				UUID:       workspaceUUID,
				ExternalID: "workspace_test",
				IsDefault:  true,
			}},
		},
		results: []db.ConsoleSearchResult{
			{Type: db.ConsoleSearchTypeAgents, ID: "agent_1", Name: "Research Agent"},
			{Type: db.ConsoleSearchTypeEnvironments, ID: "env_1", Name: "Prod Env"},
		},
	}
	principal := &auth.Principal{OrganizationUUID: orgUUID, UserExternalID: "actor"}
	req := consoleSearchRequest(orgUUID, "workspace_test", "q=research&limit=99&types=agents,environments", principal)
	rec := httptest.NewRecorder()

	handleConsoleWorkspaceSearch(store).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if store.searchCalls != 1 {
		t.Fatalf("search calls = %d, want 1", store.searchCalls)
	}
	if store.workspaceListCalls != 0 || store.workspaceLookupCalls != 1 {
		t.Fatalf("workspace calls list=%d lookup=%d, want 0/1", store.workspaceListCalls, store.workspaceLookupCalls)
	}
	if store.lastParams.WorkspaceUUID != workspaceUUID || store.lastParams.Query != "research" || store.lastParams.PerTypeLimit != maxConsoleSearchLimit {
		t.Fatalf("unexpected params: %+v", store.lastParams)
	}
	var payload consoleSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(payload.Data) != 2 || payload.Data[0].ID != "agent_1" || payload.Data[1].Type != "environments" {
		t.Fatalf("unexpected response: %+v", payload)
	}
}

func TestConsoleWorkspaceSearchValidatesEmptyAndInvalidParams(t *testing.T) {
	const (
		orgUUID       = "00000000-0000-4000-8000-000000000002"
		workspaceUUID = "00000000-0000-4000-8000-000000000001"
	)
	store := &consoleSearchTestStore{
		consoleAPIKeyScopeStore: consoleAPIKeyScopeStore{
			workspaces: []ConsoleWorkspace{{
				UUID:       workspaceUUID,
				ExternalID: "workspace_test",
			}},
		},
	}
	principal := &auth.Principal{OrganizationUUID: orgUUID, UserExternalID: "actor"}

	emptyRec := httptest.NewRecorder()
	handleConsoleWorkspaceSearch(store).ServeHTTP(emptyRec, consoleSearchRequest(orgUUID, "workspace_test", "q=+++", principal))
	if emptyRec.Code != http.StatusOK || store.searchCalls != 0 {
		t.Fatalf("empty query status=%d calls=%d, want 200/0", emptyRec.Code, store.searchCalls)
	}

	badLimitRec := httptest.NewRecorder()
	handleConsoleWorkspaceSearch(store).ServeHTTP(badLimitRec, consoleSearchRequest(orgUUID, "workspace_test", "q=a&limit=0", principal))
	if badLimitRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit status=%d, want 400", badLimitRec.Code)
	}

	badTypeRec := httptest.NewRecorder()
	handleConsoleWorkspaceSearch(store).ServeHTTP(badTypeRec, consoleSearchRequest(orgUUID, "workspace_test", "q=a&types=invalid", principal))
	if badTypeRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid type status=%d, want 400", badTypeRec.Code)
	}

	missingWorkspaceRec := httptest.NewRecorder()
	handleConsoleWorkspaceSearch(store).ServeHTTP(missingWorkspaceRec, consoleSearchRequest(orgUUID, "workspace_missing", "q=a", principal))
	if missingWorkspaceRec.Code != http.StatusNotFound {
		t.Fatalf("missing workspace status=%d, want 404", missingWorkspaceRec.Code)
	}
}
