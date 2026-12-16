package platformapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

func (f *fakeSandboxCostReporter) SandboxCostReport(_ context.Context, query db.SandboxCostQuery) (db.SandboxCostReport, error) {
	f.calls++
	f.query = query
	return f.report, f.err
}

func serveSandboxCost(t *testing.T, reporter sandboxCostReporter, enabled bool, role, target string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, target, nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("orgUuid", "org")
	ctx := context.WithValue(request.Context(), chi.RouteCtxKey, route)
	ctx = auth.WithPrincipal(ctx, auth.Principal{OrganizationUUID: "org", WorkspaceAccess: auth.WorkspaceAccess{OrganizationRole: role}})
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
		{name: "非法日期 400", role: "admin", target: "/sandbox_cost?starting_on=12/01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{}, want: http.StatusBadRequest},
		{name: "非法查询 400", role: "admin", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02&group_by=model", reporter: &fakeSandboxCostReporter{err: db.ErrInvalidState}, want: http.StatusBadRequest},
		{name: "数据库失败 500", role: "admin", target: "/sandbox_cost?starting_on=2026-12-01&ending_before=2026-12-02", reporter: &fakeSandboxCostReporter{err: errors.New("down")}, want: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := serveSandboxCost(t, tc.reporter, true, tc.role, tc.target)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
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
	syncedAt := time.Date(2026, 12, 9, 8, 15, 0, 0, time.UTC)
	reporter := &fakeSandboxCostReporter{report: db.SandboxCostReport{
		SyncedAt: &syncedAt,
		Totals:   []db.SandboxCostAmount{{Currency: "CNY", Amount: "3.000000"}},
		Daily: []db.SandboxCostReportDay{{Date: "2026-12-08", Currency: "CNY", Amount: "3.000000", Provisional: true,
			Groups: []db.SandboxCostGroup{{ID: "sesn_1", Label: "Alpha", Currency: "CNY", Amount: "3.000000"}}}},
		Groups: []db.SandboxCostGroup{{ID: "sesn_1", Label: "Alpha", Currency: "CNY", Amount: "3.000000"}},
	}}
	recorder := serveSandboxCost(t, reporter, true, "user", "/sandbox_cost?starting_on=2026-11-01&ending_before=2026-12-01&workspace_id=wrkspc_1&group_by=session")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if reporter.query.OrganizationUUID != "org" || reporter.query.WorkspaceExternalID != "wrkspc_1" || reporter.query.GroupBy != db.SandboxCostGroupSession ||
		!reporter.query.StartingAt.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("query = %+v", reporter.query)
	}
	want := `{"configured":true,"synced_at":"2026-12-09T08:15:00Z","totals":[{"currency":"CNY","amount":"3.000000"}],"daily":[{"date":"2026-12-08","currency":"CNY","amount":"3.000000","provisional":true,"groups":[{"id":"sesn_1","label":"Alpha","currency":"CNY","amount":"3.000000"}]}],"groups":[{"id":"sesn_1","label":"Alpha","currency":"CNY","amount":"3.000000"}]}`
	var got, expected any
	_ = json.Unmarshal(recorder.Body.Bytes(), &got)
	_ = json.Unmarshal([]byte(want), &expected)
	if gotJSON, _ := json.Marshal(got); string(gotJSON) != mustJSON(expected) {
		t.Fatalf("body = %s", recorder.Body.String())
	}
	defaulted := serveSandboxCost(t, reporter, true, "admin", "/sandbox_cost?starting_on=2026-11-01&ending_before=2026-12-01")
	if defaulted.Code != http.StatusOK || reporter.query.GroupBy != db.SandboxCostGroupWorkspace {
		t.Fatalf("default group = %q", reporter.query.GroupBy)
	}
}

func mustJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}
