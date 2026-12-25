package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeSandboxCostReporter struct {
	report db.SandboxCostReport
	err    error
	query  db.SandboxCostQuery
	calls  int
}

func (f *fakeSandboxCostReporter) ListConsoleWorkspaces(context.Context, string, bool) ([]ConsoleWorkspace, error) {
	return costTestWorkspaces(), nil
}

func (f *fakeSandboxCostReporter) ListUserWorkspaceRoles(context.Context, string, string) ([]db.WorkspaceRoleFact, error) {
	return []db.WorkspaceRoleFact{{WorkspaceUUID: "ws-1", Role: "workspace_user"}}, nil
}

func costTestWorkspaces() []ConsoleWorkspace {
	return []ConsoleWorkspace{
		{UUID: "ws-default", ExternalID: "wrkspc_default", OrgUUID: "org", IsDefault: true},
		{UUID: "ws-1", ExternalID: "wrkspc_1", OrgUUID: "org"},
		{UUID: "ws-2", ExternalID: "wrkspc_2", OrgUUID: "org"},
	}
}

func (f *fakeSandboxCostReporter) SandboxCostReport(_ context.Context, query db.SandboxCostQuery) (db.SandboxCostReport, error) {
	f.calls++
	f.query = query
	return f.report, f.err
}

func serveSandboxCost(t *testing.T, reporter sandboxCostStore, enabled bool, role, target string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, target, nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("orgUuid", "org")
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, route)
	ctx = auth.WithPrincipal(ctx, auth.Principal{OrganizationUUID: "org", UserUUID: "user-1", WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: role}})
	recorder := httptest.NewRecorder()
	handleSandboxCost(reporter, enabled).ServeHTTP(recorder, request.WithContext(ctx))
	return recorder
}

func TestSandboxCostFailures(t *testing.T) {
	cases := []struct {
		name     string
		role     string
		target   string
		reporter *fakeSandboxCostReporter
		want     int
	}{
		{name: "不带 workspace_id 时非管理员 403", role: "user", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{}, want: http.StatusForbidden},
		{name: "受限成员查询无权访问的工作区 403", role: "user", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02&workspace_id=wrkspc_2", reporter: &fakeSandboxCostReporter{}, want: http.StatusForbidden},
		{name: "工作区 UUID 无权访问 403", role: "user", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02&workspace_id=ws-2", reporter: &fakeSandboxCostReporter{}, want: http.StatusForbidden},
		{name: "不存在的工作区 403", role: "admin", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02&workspace_id=wrkspc_missing", reporter: &fakeSandboxCostReporter{}, want: http.StatusForbidden},
		{name: "非法日期 400", role: "admin", target: "/sandbox_cost?starting_on=12/01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{}, want: http.StatusBadRequest},
		{name: "非法查询 400", role: "admin", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{err: db.ErrInvalidState}, want: http.StatusBadRequest},
		{name: "数据库失败 500", role: "admin", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{err: errors.New("down")}, want: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := serveSandboxCost(t, tc.reporter, true, tc.role, tc.target)
			if recorder.Code != tc.want || (tc.want == http.StatusForbidden && tc.reporter.calls != 0) {
				t.Fatalf("status = %d calls = %d body = %s", recorder.Code, tc.reporter.calls, recorder.Body.String())
			}
		})
	}
}

func TestSandboxCostDisabled(t *testing.T) {
	reporter := &fakeSandboxCostReporter{}
	recorder := serveSandboxCost(t, reporter, false, "admin", "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02")
	if recorder.Code != http.StatusOK || reporter.calls != 0 {
		t.Fatalf("status = %d calls = %d", recorder.Code, reporter.calls)
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body["configured"] != false {
		t.Fatalf("body = %s", recorder.Body.String())
	}
}

func TestSandboxCostReport(t *testing.T) {
	total := db.SandboxCostTotal{Currency: "CNY", Amount: "3.000000", Provisional: true}
	reporter := &fakeSandboxCostReporter{report: db.SandboxCostReport{
		Totals: []db.SandboxCostTotal{total},
		Daily:  []db.SandboxCostReportDay{{Date: "2026-12-08", SandboxCostTotal: total}},
	}}
	cases := map[string]struct {
		role, workspace, want string
	}{
		"按 external_id 限定工作区": {role: "user", workspace: "&workspace_id=wrkspc_1", want: "ws-1"},
		"default 解析为默认工作区":    {role: "user", workspace: "&workspace_id=default", want: "ws-default"},
		"管理员查全组织":             {role: "admin"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := serveSandboxCost(t, reporter, true, tc.role, "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-10"+tc.workspace)
			want := `{"configured":true,"totals":[{"currency":"CNY","amount":"3.000000","provisional":true}],"daily":[{"date":"2026-12-08","currency":"CNY","amount":"3.000000","provisional":true}]}`
			if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != want {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
			}
			if reporter.query.OrganizationUUID != "org" || reporter.query.WorkspaceUUID != tc.want {
				t.Fatalf("query = %+v", reporter.query)
			}
		})
	}
}
