package observability

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestDashboardSpanQueriesRenderScopedSQL(t *testing.T) {
	catalog, err := dashboards()
	if err != nil {
		t.Fatal(err)
	}
	backend := NewOpenObserve(config.OpenObserveConfig{
		LogsStream:  "oma_dsh",
		SpansStream: "oma_agent_spans",
	}, nil)
	source, err := backend.scopedSpanQuery(Scope{
		OrganizationUUID: "org",
		WorkspaceUUID:    "ws",
		AgentID:          "agent_1",
		AgentVersions:    []int{2, 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name := range catalog.Queries {
		for _, params := range []sqlParams{
			{Source: source, Start: 10, From: 10, End: 20, Interval: 5},
			{Source: source, Start: 10, From: 10, End: 20, Interval: 5, Model: "m'1", Tool: "bash"},
		} {
			sql, err := catalog.renderSpan(name, params)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, required := range []string{
				"FROM oma_agent_spans",
				"service_oma_organization_uuid = 'org'",
				"service_oma_workspace_uuid = 'ws'",
				"service_oma_agent_id = 'agent_1'",
				"CAST(service_oma_agent_version AS BIGINT) IN (2, 3)",
			} {
				if !strings.Contains(sql, required) {
					t.Fatalf("%s lost tenant condition %q", name, required)
				}
			}
			if strings.Contains(sql, "{{") || strings.Contains(sql, "m'1") {
				t.Fatalf("%s rendered unsafe SQL: %s", name, sql)
			}
		}
	}
}

func TestEmptyStorageRecognizesSpanColumns(t *testing.T) {
	for _, field := range []string{"oma_tool_raw_name", "gen_ai_tool_name", "error_type", "operation_name", "service_oma_session_id"} {
		body, _ := json.Marshal(map[string]any{
			"code":    20004,
			"message": "Unknown field '" + field + "'",
		})
		if !emptyStorage(body) {
			t.Fatalf("expected emptyStorage to ignore missing field %q", field)
		}
	}
}

func TestOpenObserveDashboardRoutesByRuntimeAndDualStreamList(t *testing.T) {
	var (
		mu        sync.Mutex
		traceHits int
		logHits   int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		streamType := r.URL.Query().Get("type")
		mu.Lock()
		if streamType == "traces" {
			traceHits++
		} else {
			logHits++
		}
		mu.Unlock()
		if strings.Contains(string(body), "GROUP BY service_oma_session_id") {
			_, _ = w.Write([]byte(`{"hits":[{"session_id":"sess_span","started_at":1000,"last_event_at":5000,"error_turns":1},{"session_id":"sess_shared","started_at":2000,"last_event_at":6000,"error_turns":1}]}`))
			return
		}
		if strings.Contains(string(body), "GROUP BY oma_session_id") {
			_, _ = w.Write([]byte(`{"hits":[{"session_id":"sess_log","started_at":1500,"last_event_at":3000,"error_turns":0},{"session_id":"sess_shared","started_at":1000,"last_event_at":4000,"error_turns":2}]}`))
			return
		}
		if streamType == "traces" {
			_, _ = w.Write([]byte(`{"hits":[{"active_sessions":2,"active_sessions_previous":1}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"hits":[{"active_sessions":3,"active_sessions_previous":0}]}`))
	}))
	defer server.Close()

	backend := NewOpenObserve(config.OpenObserveConfig{
		BaseURL:      server.URL,
		Organization: "default",
		LogsStream:   "oma_dsh",
		SpansStream:  "oma_agent_spans",
	}, server.Client())
	scope := Scope{OrganizationUUID: "org", WorkspaceUUID: "ws"}
	window := Window{Start: segmentBase, End: segmentBase.Add(time.Hour)}

	rows, err := backend.Dashboard(context.Background(), scope, window, []string{"sessions_summary"}, DashboardRequest{Tab: "overview", Runtime: sessioncontract.CloudHarnessRuntime})
	if err != nil {
		t.Fatalf("cloud_harness dashboard: %v", err)
	}
	if traceHits != 1 || logHits != 0 || numberOr(rows["sessions_summary"][0]["active_sessions"]) != 2 {
		t.Fatalf("unexpected cloud_harness routing: trace=%d log=%d rows=%+v", traceHits, logHits, rows)
	}

	traceHits, logHits = 0, 0
	rows, err = backend.Dashboard(context.Background(), scope, window, []string{"sessions_summary"}, DashboardRequest{Tab: "overview", Runtime: "claude_code"})
	if err != nil {
		t.Fatalf("legacy dashboard: %v", err)
	}
	if traceHits != 0 || logHits != 1 || numberOr(rows["sessions_summary"][0]["active_sessions"]) != 3 {
		t.Fatalf("unexpected legacy routing: trace=%d log=%d rows=%+v", traceHits, logHits, rows)
	}

	traceHits, logHits = 0, 0
	rows, err = backend.Dashboard(context.Background(), scope, window, []string{"sessions_summary"}, DashboardRequest{Tab: "overview"})
	if err != nil {
		t.Fatalf("workspace dual dashboard: %v", err)
	}
	if traceHits != 1 || logHits != 1 || numberOr(rows["sessions_summary"][0]["active_sessions"]) != 5 {
		t.Fatalf("unexpected merged dashboard: trace=%d log=%d rows=%+v", traceHits, logHits, rows)
	}

	list, err := backend.List(context.Background(), scope, window, ListQuery{Sort: SortRecent})
	if err != nil {
		t.Fatalf("dual List: %v", err)
	}
	if len(list.Items) != 3 {
		t.Fatalf("merged list len = %d, want 3", len(list.Items))
	}
	if list.Items[0].SessionID != "sess_shared" || list.Items[0].StartedAt != 1000 || list.Items[0].LastEventAt != 6000 || list.Items[0].ErrorTurns != 3 {
		t.Fatalf("unexpected merged shared session: %+v", list.Items[0])
	}
}
