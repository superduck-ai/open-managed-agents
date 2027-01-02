package platformapi

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeRuntimeCostStore struct {
	orgUUID    string
	users      map[string]db.AdminUser
	workspaces map[string]db.AdminWorkspace
	members    map[string]db.AdminWorkspaceMember
	usdPerHour *big.Rat
	queries    []db.RuntimeCostQuery
	result     db.RuntimeCost
}

func (s *fakeRuntimeCostStore) GetAdminUser(_ context.Context, orgUUID, userID string) (db.AdminUser, error) {
	if orgUUID != s.orgUUID {
		return db.AdminUser{}, db.ErrNotFound
	}
	user, ok := s.users[userID]
	if !ok {
		return db.AdminUser{}, db.ErrNotFound
	}
	return user, nil
}

func (s *fakeRuntimeCostStore) GetAdminWorkspace(_ context.Context, orgUUID, workspaceID string) (db.AdminWorkspace, error) {
	if orgUUID != s.orgUUID {
		return db.AdminWorkspace{}, db.ErrNotFound
	}
	for _, ws := range s.workspaces {
		if ws.UUID == workspaceID || ws.ExternalID == workspaceID || (workspaceID == "default" && ws.IsDefault) {
			return ws, nil
		}
	}
	return db.AdminWorkspace{}, db.ErrNotFound
}

func (s *fakeRuntimeCostStore) GetAdminWorkspaceMember(_ context.Context, orgUUID, workspaceExternalID, userExternalID string) (db.AdminWorkspaceMember, error) {
	if orgUUID != s.orgUUID {
		return db.AdminWorkspaceMember{}, db.ErrNotFound
	}
	member, ok := s.members[workspaceExternalID+"\x00"+userExternalID]
	if !ok {
		return db.AdminWorkspaceMember{}, db.ErrNotFound
	}
	return member, nil
}

func (s *fakeRuntimeCostStore) RuntimeUSDPerHour() *big.Rat {
	return s.usdPerHour
}

func (s *fakeRuntimeCostStore) RuntimeCost(_ context.Context, query db.RuntimeCostQuery) (db.RuntimeCost, error) {
	s.queries = append(s.queries, query)
	return s.result, nil
}

func TestRuntimeCostWithoutWorkspaceRequiresOrganizationAdmin(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/runtime_cost?starting_on=2026-10-01&ending_before=2026-10-02", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("orgUuid", "org")
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, route)
	ctx = auth.WithPrincipal(ctx, auth.Principal{
		OrganizationUUID: "org",
		WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "user"},
	})
	recorder := httptest.NewRecorder()

	handleRuntimeCost(nil).ServeHTTP(recorder, request.WithContext(ctx))

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestRuntimeCostEnforcesWorkspaceMembershipOnHeaderQuerySplit(t *testing.T) {
	const (
		orgUUID    = "11111111-1111-4111-8111-111111111111"
		wsAUUID    = "22222222-2222-4222-8222-222222222221"
		wsBUUID    = "22222222-2222-4222-8222-222222222222"
		wsCUUID    = "22222222-2222-4222-8222-222222222223"
		wsArchUUID = "22222222-2222-4222-8222-222222222224"
		userUUID   = "33333333-3333-4333-8333-333333333331"
		adminUUID  = "33333333-3333-4333-8333-333333333332"
	)
	archivedAt := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	newStore := func() *fakeRuntimeCostStore {
		return &fakeRuntimeCostStore{
			orgUUID: orgUUID,
			users: map[string]db.AdminUser{
				"user_member": {UUID: userUUID, ExternalID: "user_member", OrganizationUUID: orgUUID, Role: "user"},
				"user_admin":  {UUID: adminUUID, ExternalID: "user_admin", OrganizationUUID: orgUUID, Role: "admin"},
			},
			workspaces: map[string]db.AdminWorkspace{
				wsAUUID:    {UUID: wsAUUID, ExternalID: "wrkspc_a", OrganizationUUID: orgUUID, IsDefault: true},
				wsBUUID:    {UUID: wsBUUID, ExternalID: "wrkspc_b", OrganizationUUID: orgUUID, IsDefault: false},
				wsCUUID:    {UUID: wsCUUID, ExternalID: "wrkspc_c", OrganizationUUID: orgUUID, IsDefault: false},
				wsArchUUID: {UUID: wsArchUUID, ExternalID: "wrkspc_archived", OrganizationUUID: orgUUID, ArchivedAt: &archivedAt},
			},
			members: map[string]db.AdminWorkspaceMember{
				"wrkspc_c\x00user_member": {WorkspaceUUID: wsCUUID, UserUUID: userUUID, WorkspaceRole: "workspace_user"},
			},
			usdPerHour: big.NewRat(1, 1),
			result: db.RuntimeCost{
				Currency: "USD",
				Total:    "42.00",
				Models:   []string{"claude-sonnet"},
				ServiceAccounts: []db.RuntimeCostFacet{
					{ID: "key_secret", Label: "restricted-key"},
				},
			},
		}
	}

	call := func(store *fakeRuntimeCostStore, principal auth.Principal, headerWS, queryWS string) *httptest.ResponseRecorder {
		target := "/runtime_cost?starting_on=2026-10-01&ending_before=2026-10-02"
		if queryWS != "" {
			target += "&workspace_id=" + queryWS
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if headerWS != "" {
			req.Header.Set("X-Workspace-ID", headerWS)
		}
		route := chi.NewRouteContext()
		route.URLParams.Add("orgUuid", orgUUID)
		ctx := context.WithValue(req.Context(), chi.RouteCtxKey, route)
		ctx = auth.WithPrincipal(ctx, principal)
		rec := httptest.NewRecorder()
		handleRuntimeCost(store).ServeHTTP(rec, req.WithContext(ctx))
		return rec
	}

	member := auth.Principal{
		OrganizationUUID:    orgUUID,
		UserUUID:            userUUID,
		UserExternalID:      "user_member",
		WorkspaceUUID:       wsAUUID,
		WorkspaceExternalID: "wrkspc_a",
		WorkspaceAccess:     auth.WorkspaceAccess{OrganizationRole: "user", Role: "workspace_user"},
	}
	admin := auth.Principal{
		OrganizationUUID:    orgUUID,
		UserUUID:            adminUUID,
		UserExternalID:      "user_admin",
		WorkspaceUUID:       wsAUUID,
		WorkspaceExternalID: "wrkspc_a",
		WorkspaceAccess:     auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin"},
	}

	t.Run("failure non-admin header wsA plus query restricted wsB returns 403 and zero billing leak", func(t *testing.T) {
		store := newStore()
		rec := call(store, member, "wrkspc_a", "wrkspc_b")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
		}
		if len(store.queries) != 0 {
			t.Fatalf("RuntimeCost was called %d times on unauthorized workspace", len(store.queries))
		}
		if strings.Contains(rec.Body.String(), "42.00") || strings.Contains(rec.Body.String(), "restricted-key") {
			t.Fatalf("billing data leaked in error response: %s", rec.Body.String())
		}
	})

	t.Run("failure non-admin querying empty, unknown, or archived workspace returns 403", func(t *testing.T) {
		for _, suffix := range []string{"", "&workspace_id=", "&workspace_id=%20%20", "&workspace_id=wrkspc_missing", "&workspace_id=wrkspc_archived"} {
			store := newStore()
			req := httptest.NewRequest(http.MethodGet, "/runtime_cost?starting_on=2026-10-01&ending_before=2026-10-02"+suffix, nil)
			req.Header.Set("X-Workspace-ID", "wrkspc_a")
			route := chi.NewRouteContext()
			route.URLParams.Add("orgUuid", orgUUID)
			ctx := auth.WithPrincipal(context.WithValue(req.Context(), chi.RouteCtxKey, route), member)
			rec := httptest.NewRecorder()
			handleRuntimeCost(store).ServeHTTP(rec, req.WithContext(ctx))
			if rec.Code != http.StatusForbidden || len(store.queries) != 0 {
				t.Fatalf("suffix %q: status=%d queries=%d", suffix, rec.Code, len(store.queries))
			}
		}
	})

	t.Run("success non-admin querying authorized workspaces succeeds with canonical external ID", func(t *testing.T) {
		for _, tc := range []struct {
			queryWS string
			wantWS  string
		}{
			{queryWS: "wrkspc_a", wantWS: "wrkspc_a"},
			{queryWS: "default", wantWS: "wrkspc_a"},
			{queryWS: wsCUUID, wantWS: "wrkspc_c"},
			{queryWS: "wrkspc_c", wantWS: "wrkspc_c"},
		} {
			store := newStore()
			rec := call(store, member, "wrkspc_a", tc.queryWS)
			if rec.Code != http.StatusOK {
				t.Fatalf("query %s: status = %d, body = %s", tc.queryWS, rec.Code, rec.Body.String())
			}
			if len(store.queries) != 1 || store.queries[0].WorkspaceExternalID != tc.wantWS {
				t.Fatalf("query %s: recorded queries = %+v, want %q", tc.queryWS, store.queries, tc.wantWS)
			}
		}
	})

	t.Run("success org admin can query org-wide and restricted workspaces", func(t *testing.T) {
		store := newStore()
		rec := call(store, admin, "wrkspc_a", "")
		if rec.Code != http.StatusOK || len(store.queries) != 1 || store.queries[0].WorkspaceExternalID != "" {
			t.Fatalf("org-wide admin query: status=%d queries=%+v", rec.Code, store.queries)
		}

		store = newStore()
		rec = call(store, admin, "wrkspc_a", "wrkspc_b")
		if rec.Code != http.StatusOK || len(store.queries) != 1 || store.queries[0].WorkspaceExternalID != "wrkspc_b" {
			t.Fatalf("workspace admin query: status=%d queries=%+v", rec.Code, store.queries)
		}
	})
}
