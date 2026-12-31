package platformapi

import (
	"compress/gzip"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type overviewTestStore struct {
	consoleAPIKeyScopeStore
	rows  []db.WorkspaceOverviewBucket
	query db.WorkspaceOverviewQuery
	calls int
	err   error
}

func (s *overviewTestStore) LoadWorkspaceOverview(_ context.Context, query db.WorkspaceOverviewQuery) (db.WorkspaceOverviewData, error) {
	s.query = query
	s.calls++
	return db.WorkspaceOverviewData{AgentCount: 4, Buckets: s.rows}, s.err
}

type overviewDeniedStore struct{ *overviewTestStore }

func (s overviewDeniedStore) GetAdminUser(_ context.Context, org, user string) (db.AdminUser, error) {
	return db.AdminUser{UUID: "00000000-0000-4000-8000-000000000003", ExternalID: user, OrganizationUUID: org, Role: "user"}, nil
}

func TestWorkspaceOverview(t *testing.T) {
	newStore := func() *overviewTestStore {
		return &overviewTestStore{consoleAPIKeyScopeStore: consoleAPIKeyScopeStore{workspaces: []ConsoleWorkspace{{UUID: "00000000-0000-4000-8000-000000000001", ExternalID: "workspace_test"}}}}
	}
	t.Run("denies organization mismatch before reading data", func(t *testing.T) {
		store := newStore()
		r := consoleWorkspaceAPIKeyTestRequest("workspace_test")
		r = r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{OrganizationUUID: "other", UserExternalID: "actor"}))
		w := httptest.NewRecorder()
		handleWorkspaceOverview(store).ServeHTTP(w, r)
		if w.Code == http.StatusOK || store.calls != 0 {
			t.Fatalf("status=%d calls=%d", w.Code, store.calls)
		}
	})
	t.Run("denies a workspace without membership before aggregation", func(t *testing.T) {
		store := newStore()
		w := httptest.NewRecorder()
		handleWorkspaceOverview(overviewDeniedStore{store}).ServeHTTP(w, consoleWorkspaceAPIKeyTestRequest("workspace_test"))
		if w.Code != http.StatusForbidden || store.calls != 0 {
			t.Fatalf("status=%d calls=%d", w.Code, store.calls)
		}
	})

	t.Run("rejects missing workspace", func(t *testing.T) {
		store := newStore()
		w := httptest.NewRecorder()
		handleWorkspaceOverview(store).ServeHTTP(w, consoleWorkspaceAPIKeyTestRequest("missing"))
		if w.Code != http.StatusNotFound || store.calls != 0 {
			t.Fatalf("status=%d calls=%d", w.Code, store.calls)
		}
	})
	t.Run("does not turn query errors into empty data", func(t *testing.T) {
		store := newStore()
		store.err = errors.New("query failed")
		w := httptest.NewRecorder()
		handleWorkspaceOverview(store).ServeHTTP(w, consoleWorkspaceAPIKeyTestRequest("workspace_test"))
		if w.Code != http.StatusInternalServerError {
			t.Fatal(w.Code)
		}
	})
	t.Run("aggregates daily rows consistently within resolved scope", func(t *testing.T) {
		store := newStore()
		at := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
		store.rows = []db.WorkspaceOverviewBucket{{Date: "2026-11-05", AgentID: "agent_a", AgentName: "A", SessionCount: 2, FailedSessionCount: 1, LastRunAt: at.Add(-24 * time.Hour)}, {Date: "2026-11-06", AgentID: "agent_a", AgentName: "A", SessionCount: 3, LastRunAt: at}, {Date: "2026-11-06", AgentID: "agent_b", AgentName: "B", SessionCount: 1, LastRunAt: at}}
		r := consoleWorkspaceAPIKeyTestRequest("workspace_test")
		r.URL.RawQuery = "days=7&timezone=Asia%2FShanghai"
		w := httptest.NewRecorder()
		handleWorkspaceOverview(store).ServeHTTP(w, r)
		var report workspaceOverview
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || report.SessionCount != 6 || report.FailedSessionCount != 1 || report.ActiveAgentCount != 2 || report.AgentCount != 4 || len(report.Daily) != 3 || report.Agents[0].SessionCount != 5 || !report.Agents[0].LastRunAt.Equal(at) {
			t.Fatalf("status=%d report=%+v", w.Code, report)
		}
		if store.query.WorkspaceUUID != store.workspaces[0].UUID || store.query.OrganizationUUID == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("scope or cache header missing")
		}
	})
	t.Run("uses latest snapshot name and run time for same-day missing agent buckets", func(t *testing.T) {
		store := newStore()
		earlier := time.Date(2026, 12, 30, 21, 59, 58, 0, time.UTC)
		later := time.Date(2026, 12, 30, 21, 59, 59, 0, time.UTC)
		store.rows = []db.WorkspaceOverviewBucket{
			{Date: "2026-12-30", AgentID: "agent_193", AgentName: "agent_193", SessionCount: 1, FailedSessionCount: 1, LastRunAt: earlier},
			{Date: "2026-12-30", AgentID: "agent_193", AgentName: "tracker", SessionCount: 1, FailedSessionCount: 1, LastRunAt: later},
		}
		w := httptest.NewRecorder()
		handleWorkspaceOverview(store).ServeHTTP(w, consoleWorkspaceAPIKeyTestRequest("workspace_test"))
		var report workspaceOverview
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || len(report.Agents) != 1 || report.Agents[0].Name != "tracker" || !report.Agents[0].LastRunAt.Equal(later) || report.Agents[0].SessionCount != 2 {
			t.Fatalf("status=%d report=%+v", w.Code, report)
		}
	})
	t.Run("empty results use arrays", func(t *testing.T) {
		w := httptest.NewRecorder()
		handleWorkspaceOverview(newStore()).ServeHTTP(w, consoleWorkspaceAPIKeyTestRequest("workspace_test"))
		var report workspaceOverview
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || report.Daily == nil || report.Agents == nil || report.SessionCount != 0 {
			t.Fatalf("%+v", report)
		}
	})
	t.Run("compresses overview response when client accepts gzip", func(t *testing.T) {
		store := newStore()
		at := time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
		for i := range 111 {
			store.rows = append(store.rows, db.WorkspaceOverviewBucket{
				Date:         fmt.Sprintf("2026-10-%02d", (i%28)+1),
				AgentID:      fmt.Sprintf("agent_01KTEST%04d", i),
				AgentName:    fmt.Sprintf("Overview Test Agent %03d", i),
				SessionCount: int64(20 + (i % 30)),
				LastRunAt:    at,
			})
		}
		router := chi.NewRouter()
		router.Route("/api/organizations/{orgUuid}", func(r chi.Router) {
			RegisterWorkspaceOverviewRoute(r, store)
		})
		makeReq := func(acceptEncoding string) *http.Request {
			req := httptest.NewRequest(http.MethodGet, "/api/organizations/00000000-0000-4000-8000-000000000002/workspaces/workspace_test/overview?days=30&timezone=Asia%2FShanghai", nil)
			if acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", acceptEncoding)
			}
			return req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
				OrganizationUUID: "00000000-0000-4000-8000-000000000002",
				UserExternalID:   "actor",
				WorkspaceAccess:  auth.WorkspaceAccess{OrganizationRole: "admin", Role: "workspace_admin"},
			}))
		}

		plainRec := httptest.NewRecorder()
		router.ServeHTTP(plainRec, makeReq(""))
		if plainRec.Code != http.StatusOK || plainRec.Header().Get("Content-Encoding") != "" || !strings.Contains(plainRec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("plain status=%d encoding=%q vary=%q", plainRec.Code, plainRec.Header().Get("Content-Encoding"), plainRec.Header().Get("Vary"))
		}

		for _, header := range []string{"gzip;q=0, identity;q=1", "notgzip", "deflate"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, makeReq(header))
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
				t.Fatalf("accept-encoding=%q status=%d encoding=%q vary=%q", header, rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
			}
			var report workspaceOverview
			if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
				t.Fatalf("accept-encoding=%q plain JSON unmarshal failed: %v", header, err)
			}
			if report.ActiveAgentCount != 111 {
				t.Fatalf("accept-encoding=%q active_agent_count=%d, want 111", header, report.ActiveAgentCount)
			}
		}

		gzipRec := httptest.NewRecorder()
		router.ServeHTTP(gzipRec, makeReq("gzip, deflate, br"))
		if gzipRec.Code != http.StatusOK || gzipRec.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(gzipRec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("gzip status=%d encoding=%q vary=%q", gzipRec.Code, gzipRec.Header().Get("Content-Encoding"), gzipRec.Header().Get("Vary"))
		}
		if gzipRec.Body.Len() >= plainRec.Body.Len()/4 {
			t.Fatalf("expected strong gzip compression: plain=%d gzip=%d", plainRec.Body.Len(), gzipRec.Body.Len())
		}
		reader, err := gzip.NewReader(gzipRec.Body)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		decoded, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		var plainReport, gzipReport workspaceOverview
		if err := json.Unmarshal(plainRec.Body.Bytes(), &plainReport); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(decoded, &gzipReport); err != nil {
			t.Fatal(err)
		}
		if gzipReport.AgentCount != plainReport.AgentCount ||
			gzipReport.SessionCount != plainReport.SessionCount ||
			gzipReport.FailedSessionCount != plainReport.FailedSessionCount ||
			gzipReport.ActiveAgentCount != plainReport.ActiveAgentCount ||
			len(gzipReport.Daily) != len(plainReport.Daily) ||
			len(gzipReport.Agents) != len(plainReport.Agents) ||
			gzipReport.Agents[0] != plainReport.Agents[0] {
			t.Fatalf("gunzipped overview diverged: got=%+v want=%+v", gzipReport, plainReport)
		}
	})
}

func TestOverviewWindow(t *testing.T) {
	for _, raw := range []string{"days=8", "days=-1", "timezone=Invalid%2FZone", "timezone=Local"} {
		r := httptest.NewRequest("GET", "/?"+raw, nil)
		w := httptest.NewRecorder()
		if _, ok := parseOverviewQuery(w, r, time.Now()); ok || w.Code != 400 {
			t.Fatalf("accepted %s", raw)
		}
	}
	for _, tc := range []struct {
		zone  string
		now   string
		start string
	}{{"Asia/Shanghai", "2026-11-06T01:00:00Z", "2026-10-30T16:00:00Z"}, {"America/New_York", "2026-11-03T12:00:00Z", "2026-10-28T04:00:00Z"}} {
		now, err := time.Parse(time.RFC3339, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/?days=7&timezone="+tc.zone, nil)
		q, ok := parseOverviewQuery(httptest.NewRecorder(), r, now)
		if !ok || q.Start.Format(time.RFC3339) != tc.start || !q.End.Equal(now) {
			t.Fatalf("%s: %+v", tc.zone, q)
		}
	}
}
