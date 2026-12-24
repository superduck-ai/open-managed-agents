package platformapi

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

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

type fakeRuntimeCostStore struct {
	fakeSandboxCostReporter
	query db.RuntimeCostQuery
	calls int
}

func (f *fakeRuntimeCostStore) RuntimeUSDPerHour() *big.Rat {
	return big.NewRat(1, 100)
}

func (f *fakeRuntimeCostStore) RuntimeCost(_ context.Context, query db.RuntimeCostQuery) (db.RuntimeCost, error) {
	f.calls++
	f.query = query
	return db.RuntimeCost{Currency: "USD", Total: "0.00"}, nil
}

func serveRuntimeCost(store runtimeCostStore, role, target string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("orgUuid", "org")
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, route)
	ctx = auth.WithPrincipal(ctx, auth.Principal{OrganizationUUID: "org", UserUUID: "user-1", WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: role}})
	recorder := httptest.NewRecorder()
	handleRuntimeCost(store).ServeHTTP(recorder, request.WithContext(ctx))
	return recorder
}

func TestRuntimeCostWorkspaceScope(t *testing.T) {
	const dates = "/runtime_cost?starting_on=2026-10-01&ending_before=2026-10-02"
	t.Run("受限成员查询无权访问的工作区 403", func(t *testing.T) {
		store := &fakeRuntimeCostStore{}
		if recorder := serveRuntimeCost(store, "user", dates+"&workspace_id=wrkspc_2"); recorder.Code != http.StatusForbidden || store.calls != 0 {
			t.Fatalf("status = %d calls = %d", recorder.Code, store.calls)
		}
	})
	cases := map[string]struct {
		role, workspace, want string
	}{
		"default 解析为默认工作区":        {role: "user", workspace: "&workspace_id=default", want: "ws-default"},
		"external_id 按 UUID 过滤":   {role: "user", workspace: "&workspace_id=wrkspc_1", want: "ws-1"},
		"管理员不带 workspace_id 查全组织": {role: "admin", workspace: "", want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeRuntimeCostStore{}
			recorder := serveRuntimeCost(store, tc.role, dates+tc.workspace)
			if recorder.Code != http.StatusOK || store.query.WorkspaceUUID != tc.want || store.query.OrganizationUUID != "org" {
				t.Fatalf("status = %d query = %+v", recorder.Code, store.query)
			}
		})
	}
}
