package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/platformsession"
)

const (
	selectorTestOrgUUID    = "10000000-0000-4000-8000-000000000001"
	selectorTestOtherOrg   = "10000000-0000-4000-8000-000000000099"
	selectorTestUserUUID   = "20000000-0000-4000-8000-000000000001"
	selectorTestUserExtID  = "user_01selector000000000001"
	selectorTestWsAUUID    = "30000000-0000-4000-8000-000000000001"
	selectorTestWsAExtID   = "wrkspc_01selector0000000001"
	selectorTestWsBUUID    = "30000000-0000-4000-8000-000000000002"
	selectorTestWsBExtID   = "wrkspc_01selector0000000002"
	selectorTestSessionKey = "selector-route-test-session"
	selectorTestAPIKeyUUID = "70000000-0000-4000-8000-000000000001"
	selectorTestAPIKeyExt  = "apikey_01selector0000000001"
)

type capturedSQLQuery struct {
	SQL  string
	Args []driver.NamedValue
}

type selectorRouteStub struct {
	mu      sync.Mutex
	queries []capturedSQLQuery
}

func (s *selectorRouteStub) reset() {
	s.mu.Lock()
	s.queries = nil
	s.mu.Unlock()
}

func (s *selectorRouteStub) snapshot() []capturedSQLQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]capturedSQLQuery, len(s.queries))
	copy(out, s.queries)
	return out
}

func (s *selectorRouteStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *selectorRouteStub) Driver() driver.Driver                        { return nil }
func (s *selectorRouteStub) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("unused") }
func (s *selectorRouteStub) Close() error                                 { return nil }
func (s *selectorRouteStub) Begin() (driver.Tx, error)                    { return nil, errors.New("unused") }

func (s *selectorRouteStub) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	s.mu.Lock()
	s.queries = append(s.queries, capturedSQLQuery{SQL: query, Args: append([]driver.NamedValue(nil), args...)})
	s.mu.Unlock()

	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	upper := strings.ToUpper(query)
	switch {
	case strings.Contains(upper, "FROM API_KEYS"):
		return &stubDriverRows{
			cols: []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "workspace_external_id", "runtime_user_uuid"},
			rows: [][]driver.Value{{selectorTestAPIKeyUUID, selectorTestAPIKeyExt, selectorTestOrgUUID, selectorTestWsAUUID, selectorTestWsAExtID, selectorTestUserUUID}},
		}, nil
	case strings.Contains(upper, "FROM USERS"):
		return &stubDriverRows{
			cols: []string{"uuid", "external_id", "organization_uuid", "email", "name", "role", "added_at"},
			rows: [][]driver.Value{{selectorTestUserUUID, selectorTestUserExtID, selectorTestOrgUUID, "member@example.local", "Member", "user", now}},
		}, nil
	case strings.Contains(upper, "FROM WORKSPACES") && strings.Contains(upper, "AS ORG_UUID"):
		return &stubDriverRows{
			cols: []string{"uuid", "external_id", "org_uuid", "name", "is_default", "display_color", "color", "data_residency", "external_key_id", "tags", "archived_at", "created_at", "updated_at"},
			rows: [][]driver.Value{
				{selectorTestWsAUUID, selectorTestWsAExtID, selectorTestOrgUUID, "Workspace A", true, "#000000", "#000000", []byte(`{}`), nil, []byte(`{}`), nil, now, now},
				{selectorTestWsBUUID, selectorTestWsBExtID, selectorTestOrgUUID, "Workspace B", false, "#111111", "#111111", []byte(`{}`), nil, []byte(`{}`), nil, now, now},
			},
		}, nil
	case strings.Contains(upper, "FROM WORKSPACES"):
		target := stringArgAt(args, 1)
		wsUUID, wsExt, wsName, isDef := selectorTestWsAUUID, selectorTestWsAExtID, "Workspace A", true
		if target == selectorTestWsBUUID || target == selectorTestWsBExtID {
			wsUUID, wsExt, wsName, isDef = selectorTestWsBUUID, selectorTestWsBExtID, "Workspace B", false
		}
		return &stubDriverRows{
			cols: []string{"uuid", "external_id", "organization_uuid", "name", "is_default", "created_at", "updated_at", "archived_at", "compartment_id", "display_color", "data_residency", "external_key_id", "tags"},
			rows: [][]driver.Value{{wsUUID, wsExt, selectorTestOrgUUID, wsName, isDef, now, now, nil, "", "#000000", []byte(`{}`), nil, []byte(`{}`)}},
		}, nil
	case strings.Contains(upper, "FROM WORKSPACE_MEMBERS"):
		return &stubDriverRows{cols: []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "workspace_external_id", "user_uuid", "user_external_id", "workspace_role", "created_at", "updated_at"}}, nil
	case strings.Contains(upper, "FROM ORGANIZATIONS"):
		return &stubDriverRows{cols: []string{"uuid", "name", "created_at", "updated_at"}}, nil
	case strings.Contains(upper, "FROM VAULTS"):
		return s.queryVaultRows(args, now), nil
	case strings.Contains(upper, "FROM MEMORY_STORES"):
		return s.queryMemoryStoreRows(args, now), nil
	case strings.Contains(upper, "FROM FILES"):
		return s.queryFileRows(args, now), nil
	case strings.Contains(upper, "SELECT COUNT(*)"):
		return &stubDriverRows{cols: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(upper, "FROM SKILLS") || strings.Contains(upper, "FROM BUILTIN_SKILLS"):
		return &stubDriverRows{cols: []string{"uuid", "external_id", "workspace_uuid", "created_by_api_key_uuid", "display_title", "icon_key", "latest_version", "source", "created_at", "updated_at", "deleted_at"}}, nil
	default:
		return &stubDriverRows{cols: []string{"id"}}, nil
	}
}

func (s *selectorRouteStub) queryVaultRows(args []driver.NamedValue, now time.Time) driver.Rows {
	ws := stringArgAt(args, 0)
	all := [][]driver.Value{
		{"40000000-0000-4000-8000-000000000001", "vlt_wsA00000000000000001", selectorTestOrgUUID, selectorTestWsAUUID, nil, "Shared Secret", []byte(`{}`), now, now, nil, nil},
		{"40000000-0000-4000-8000-000000000002", "vlt_wsB00000000000000002", selectorTestOrgUUID, selectorTestWsBUUID, nil, "Shared Secret", []byte(`{}`), now, now, nil, nil},
	}
	return &stubDriverRows{
		cols: []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid", "display_name", "metadata", "created_at", "updated_at", "archived_at", "deleted_at"},
		rows: filterRowsByWorkspace(all, 3, ws),
	}
}

func (s *selectorRouteStub) queryMemoryStoreRows(args []driver.NamedValue, now time.Time) driver.Rows {
	ws := stringArgAt(args, 0)
	all := [][]driver.Value{
		{"50000000-0000-4000-8000-000000000001", "memstore_wsA000000000001", selectorTestOrgUUID, selectorTestWsAUUID, nil, "Shared Memory", "notes", []byte(`{}`), now, now, nil, nil},
		{"50000000-0000-4000-8000-000000000002", "memstore_wsB000000000002", selectorTestOrgUUID, selectorTestWsBUUID, nil, "Shared Memory", "notes", []byte(`{}`), now, now, nil, nil},
	}
	return &stubDriverRows{
		cols: []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid", "name", "description", "metadata", "created_at", "updated_at", "archived_at", "deleted_at"},
		rows: filterRowsByWorkspace(all, 3, ws),
	}
}

func (s *selectorRouteStub) queryFileRows(args []driver.NamedValue, now time.Time) driver.Rows {
	ws := stringArgAt(args, 0)
	all := [][]driver.Value{
		{"60000000-0000-4000-8000-000000000001", "file_wsA0000000000000001", selectorTestWsAUUID, "Shared.csv", "text/csv", int64(42), "sha1", "files", "k1", true, nil, nil, nil, now},
		{"60000000-0000-4000-8000-000000000002", "file_wsB0000000000000002", selectorTestWsBUUID, "Shared.csv", "text/csv", int64(42), "sha2", "files", "k2", true, nil, nil, nil, now},
	}
	return &stubDriverRows{
		cols: []string{"uuid", "external_id", "workspace_uuid", "filename", "mime_type", "size_bytes", "sha256", "s3_bucket", "s3_key", "downloadable", "scope_type", "scope_id", "created_by_api_key_uuid", "created_at"},
		rows: filterRowsByWorkspace(all, 2, ws),
	}
}

func filterRowsByWorkspace(rows [][]driver.Value, wsCol int, ws string) [][]driver.Value {
	var matched [][]driver.Value
	for _, row := range rows {
		if row[wsCol] == ws {
			matched = append(matched, row)
		}
	}
	return matched
}

func stringArgAt(args []driver.NamedValue, index int) string {
	if index < len(args) {
		if value, ok := args[index].Value.(string); ok {
			return value
		}
	}
	return ""
}

type stubDriverRows struct {
	cols  []string
	rows  [][]driver.Value
	index int
}

func (r *stubDriverRows) Columns() []string { return r.cols }
func (r *stubDriverRows) Close() error      { return nil }
func (r *stubDriverRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func newSelectorRouteTestServer(t *testing.T, stub *selectorRouteStub) *Server {
	t.Helper()
	sqlDB := sql.OpenDB(stub)
	t.Cleanup(func() { _ = sqlDB.Close() })
	store := platformsession.NewMemoryStore()
	if err := store.Save(t.Context(), selectorTestSessionKey, platformsession.Session{
		UserUUID:         selectorTestUserUUID,
		UserExternalID:   selectorTestUserExtID,
		VerifiedEmail:    "member@example.local",
		OrganizationUUID: selectorTestOrgUUID,
		WorkspaceUUID:    selectorTestWsAUUID,
		ExpiresAt:        new(time.Now().Add(time.Hour)),
	}); err != nil {
		t.Fatalf("save platform session: %v", err)
	}
	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create code session credentials: %v", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create filestore credentials: %v", err)
	}
	return NewServer(ServerDeps{
		DB:                     db.NewForTestWithSQLDB(sqlDB),
		PlatformStore:          store,
		CodeSessionCredentials: credentials,
		FilestoreCredentials:   filestoreCredentials,
	})
}

func TestConsoleSelectorSearchRoutesRequirePlatformSessionAuth(t *testing.T) {
	server := newSelectorRouteTestServer(t, &selectorRouteStub{})
	paths := []string{
		"/api/console/organizations/" + selectorTestOrgUUID + "/workspaces/default/vaults?search=prod",
		"/api/console/organizations/" + selectorTestOrgUUID + "/workspaces/default/memory_stores?search=notes",
		"/api/console/organizations/" + selectorTestOrgUUID + "/workspaces/default/files?search=report",
	}
	for _, path := range paths {
		t.Run("unauthenticated "+path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", recorder.Code, recorder.Body.String())
			}
		})
		t.Run("api key rejected "+path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("x-api-key", "sk-ant-test-key")
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, req)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401: %s", recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestConsoleSelectorSearchCrossWorkspaceIsolationAndTargetMatch(t *testing.T) {
	stub := &selectorRouteStub{}
	server := newSelectorRouteTestServer(t, stub)

	newSessionReq := func(path string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: "sessionKey", Value: selectorTestSessionKey})
		return req
	}

	for _, resource := range []string{"vaults", "memory_stores", "files", "skills"} {
		t.Run("cross-workspace denied "+resource, func(t *testing.T) {
			path := "/api/console/organizations/" + selectorTestOrgUUID + "/workspaces/" + selectorTestWsBExtID + "/" + resource + "?search=Shared"
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, newSessionReq(path))
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", recorder.Code, recorder.Body.String())
			}
		})
		t.Run("cross-organization rejected "+resource, func(t *testing.T) {
			path := "/api/console/organizations/" + selectorTestOtherOrg + "/workspaces/" + selectorTestWsAExtID + "/" + resource + "?search=Shared"
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, newSessionReq(path))
			if recorder.Code != http.StatusForbidden && recorder.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 403 or 404: %s", recorder.Code, recorder.Body.String())
			}
		})
	}

	cases := []struct {
		resource string
		wantID   string
		table    string
	}{
		{resource: "vaults", wantID: "vlt_wsA00000000000000001", table: "FROM VAULTS"},
		{resource: "memory_stores", wantID: "memstore_wsA000000000001", table: "FROM MEMORY_STORES"},
		{resource: "files", wantID: "file_wsA0000000000000001", table: "FROM FILES"},
	}
	for _, tc := range cases {
		t.Run("target workspace match "+tc.resource, func(t *testing.T) {
			stub.reset()
			path := "/api/console/organizations/" + selectorTestOrgUUID + "/workspaces/" + selectorTestWsAExtID + "/" + tc.resource + "?search=Shared"
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, newSessionReq(path))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
			}
			var payload struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if len(payload.Data) != 1 || payload.Data[0].ID != tc.wantID {
				t.Fatalf("data = %+v, want only %s", payload.Data, tc.wantID)
			}
			foundSearchQuery := false
			for _, q := range stub.snapshot() {
				if strings.Contains(strings.ToUpper(q.SQL), tc.table) && strings.Contains(strings.ToUpper(q.SQL), "ILIKE") {
					foundSearchQuery = true
					if stringArgAt(q.Args, 0) != selectorTestWsAUUID || stringArgAt(q.Args, 1) != "%Shared%" {
						t.Fatalf("unexpected search query args: %+v", q.Args)
					}
				}
			}
			if !foundSearchQuery {
				t.Fatalf("expected ILIKE query against %s", tc.table)
			}
		})
	}
}

func TestPublicV1ListRoutesIgnoreUnknownSearchParam(t *testing.T) {
	stub := &selectorRouteStub{}
	server := newSelectorRouteTestServer(t, stub)

	routes := []struct {
		path       string
		betaHeader string
	}{
		{path: "/v1/vaults?search=Shared&limit=5"},
		{path: "/v1/memory_stores?search=Shared&limit=5"},
		{path: "/v1/files?beta=true&search=Shared&limit=5", betaHeader: "files-api-2025-04-14"},
		{path: "/v1/skills?beta=true&search=Shared&limit=5", betaHeader: "skills-2025-10-02"},
	}
	authModes := []struct {
		name  string
		apply func(*http.Request)
	}{
		{
			name: "session",
			apply: func(req *http.Request) {
				req.AddCookie(&http.Cookie{Name: "sessionKey", Value: selectorTestSessionKey})
			},
		},
		{
			name: "api_key",
			apply: func(req *http.Request) {
				req.Header.Set("x-api-key", "sk-ant-selector-route-test")
			},
		},
	}
	for _, route := range routes {
		for _, mode := range authModes {
			t.Run(mode.name+" "+route.path, func(t *testing.T) {
				stub.reset()
				req := httptest.NewRequest(http.MethodGet, route.path, nil)
				mode.apply(req)
				if route.betaHeader != "" {
					req.Header.Set("anthropic-beta", route.betaHeader)
				}
				recorder := httptest.NewRecorder()
				server.ServeHTTP(recorder, req)
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
				}
				for _, q := range stub.snapshot() {
					if strings.Contains(strings.ToUpper(q.SQL), "ILIKE") {
						t.Fatalf("public route %s executed ILIKE query: %s", route.path, q.SQL)
					}
					for _, arg := range q.Args {
						if value, ok := arg.Value.(string); ok && strings.Contains(value, "Shared") {
							t.Fatalf("public route %s bound search arg %q", route.path, value)
						}
					}
				}
			})
		}
	}
}
