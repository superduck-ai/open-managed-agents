package environments

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestEnvironmentCreateValidatesBodyRegardlessOfBeta(t *testing.T) {
	handler := NewHandler(config.Config{}, nil, nil)
	tests := []struct {
		name   string
		query  string
		header string
	}{
		{name: "omitted"},
		{name: "false", query: "?beta=false"},
		{name: "legacy", query: "?beta=true", header: "managed-agents-2026-04-01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/"+tt.query, strings.NewReader(`{}`))
			if tt.header != "" {
				request.Header.Set("Anthropic-Beta", tt.header)
			}
			request = request.WithContext(auth.WithPrincipal(request.Context(), auth.Principal{CredentialType: auth.CredentialTypeAPIKey}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"message":"name is required"`) {
				t.Fatalf("create response = %d %s, want 400 with name validation error", response.Code, response.Body.String())
			}
		})
	}
}

func TestDecodeEnvironmentWorkStopForceRejectsInvalidBodies(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{`},
		{name: "non object", body: `[]`},
		{name: "oversized", body: `{"force":"` + strings.Repeat("x", maxEnvironmentBodySize) + `"}`},
		{name: "invalid force", body: `{"force":"yes"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))

			if _, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request); err == nil {
				t.Fatal("decodeEnvironmentWorkStopForce() error = nil")
			}
		})
	}
}

func TestDecodeEnvironmentWorkStopForcePreservesEmptyBody(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", nil)

	force, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatalf("decodeEnvironmentWorkStopForce() error = %v", err)
	}
	if force {
		t.Fatal("decodeEnvironmentWorkStopForce() = true, want false")
	}
}

func TestDecodeEnvironmentWorkStopForceDecodesFirstObject(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"force":true} trailing`))

	force, err := decodeEnvironmentWorkStopForce(httptest.NewRecorder(), request)
	if err != nil {
		t.Fatalf("decodeEnvironmentWorkStopForce() error = %v", err)
	}
	if !force {
		t.Fatal("decodeEnvironmentWorkStopForce() = false, want true")
	}
}

func newEnvTestServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	return srv
}

func TestForceStopKillInvalidatesSharedProviderPendingConnect(t *testing.T) {
	var starts, deletes atomic.Int32
	envd := newEnvTestServer(t, func(w http.ResponseWriter, _ *http.Request) { starts.Add(1); w.WriteHeader(200) })
	entered, release := make(chan struct{}), make(chan struct{})
	api := newEnvTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
			close(entered)
			<-release
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	cfg := config.E2BConfig{
		APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: api.URL, SandboxURL: api.URL,
		RequestTimeout: 2 * time.Second, SandboxTimeout: 20 * time.Second,
	}
	shared := e2bruntime.NewProvider(cfg)
	handler := NewHandler(config.Config{E2B: cfg}, nil, nil).WithSandboxKiller(shared)
	done := make(chan error, 1)
	go func() { done <- shared.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil) }()
	<-entered
	killDone := make(chan error, 1)
	go func() { killDone <- handler.killProviderSandbox(t.Context(), "sbx_force") }()
	if <-done == nil {
		close(release)
		t.Fatal("StartBackgroundCommand() succeeded after force-stop Kill")
	}
	close(release)
	if err := <-killDone; err != nil || deletes.Load() != 1 || starts.Load() != 0 {
		t.Fatalf("kill=%v deletes=%d starts=%d", err, deletes.Load(), starts.Load())
	}
}

type multiAttemptSandboxRow struct {
	uuid, externalID  string
	providerSandboxID *string
	state             string
	createdAt         time.Time
}

type multiAttemptStubState struct {
	mu           sync.Mutex
	rows         []multiAttemptSandboxRow
	keepStopping bool
}

type multiAttemptStubConn struct {
	now   time.Time
	state *multiAttemptStubState
}

func (c multiAttemptStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c multiAttemptStubConn) Driver() driver.Driver                        { return c }
func (multiAttemptStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (multiAttemptStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (multiAttemptStubConn) Close() error              { return nil }
func (multiAttemptStubConn) Begin() (driver.Tx, error) { return multiAttemptStubTx{}, nil }
func (multiAttemptStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return multiAttemptStubTx{}, nil
}

type multiAttemptStubTx struct{}

func (multiAttemptStubTx) Commit() error   { return nil }
func (multiAttemptStubTx) Rollback() error { return nil }

func (c multiAttemptStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "UPDATE environment_sandboxes") {
		return driver.RowsAffected(1), nil
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	for i := range c.state.rows {
		row := &c.state.rows[i]
		switch {
		case strings.Contains(query, "SET state = 'stopping'"):
			if row.externalID == args[1].Value && row.providerSandboxID != nil && *row.providerSandboxID == args[2].Value && slices.Contains([]string{"creating", "running", "paused", "stopping", "failed"}, row.state) {
				row.state = "stopping"
				return driver.RowsAffected(1), nil
			}
		case strings.Contains(query, "SET last_error =") && strings.Contains(query, "state = 'stopping'"):
			if row.externalID == args[2].Value && row.providerSandboxID != nil && *row.providerSandboxID == args[3].Value && row.state == "stopping" {
				return driver.RowsAffected(1), nil
			}
		default:
			if row.externalID == args[1].Value {
				next, _ := args[2].Value.(string)
				if c.state.keepStopping && next == "stopped" {
					row.state = "stopping"
				} else {
					row.state = next
				}
				return driver.RowsAffected(1), nil
			}
		}
	}
	return driver.RowsAffected(0), nil
}

var (
	stubEnvCols  = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,name,description,config,metadata,scope,provider,resolved_template,resolved_build_job_id,resolved_packages,build_job_id,created_at,updated_at,archived_at,deleted_at", ",")
	stubSbxCols  = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,stop_reason,metadata,last_error,phase_state,phase_started_at,lease_expires_at,port_protected_until,created_at,updated_at,stopped_at,pause_pending", ",")
	stubWorkCols = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,session_external_id,metadata,secret,state,claimed_by_worker_id,claim_expires_at,acknowledged_at,started_at,latest_heartbeat_at,heartbeat_ttl_seconds,stop_requested_at,stopped_at,created_at,updated_at,deleted_at,queued_at,trace_parent", ",")
)

func (c multiAttemptStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID, wrkID, keyID    = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
		envID, wrkRowID, sesID = "00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005", "00000000-0000-0000-0000-000000000006"
	)
	switch {
	case strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{columns: stubEnvCols, rows: [][]driver.Value{{
			envID, "env_multi", orgID, wrkID, keyID, "multi-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
			"base", nil, []byte(`{}`), nil, c.now, c.now, nil, nil,
		}}}, nil
	case strings.Contains(query, "UPDATE environment_sandboxes") && strings.Contains(query, "RETURNING"):
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		cols := []string{"prev_state", "prev_phase_state", "prev_phase_started_at", "prev_lease_expires_at", "prev_port_protected_until", "db_now", "state"}
		res := &multiAttemptStubRows{columns: cols}
		next, _ := args[0].Value.(string)
		extID, _ := args[2].Value.(string)
		for i := range c.state.rows {
			row := &c.state.rows[i]
			if row.externalID == extID {
				prev := row.state
				if c.state.keepStopping && next == "stopped" {
					row.state = "stopping"
				} else {
					row.state = next
				}
				res.rows = append(res.rows, []driver.Value{prev, "stopping", c.now, nil, nil, c.now, row.state})
				break
			}
		}
		return res, nil
	case strings.Contains(query, "FOR UPDATE OF s"):
		return &multiAttemptStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{sesID}}}, nil
	case strings.Contains(query, "SELECT state, provider_sandbox_id") && strings.Contains(query, "FROM environment_sandboxes"):
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		res := &multiAttemptStubRows{columns: []string{"state", "provider_sandbox_id"}}
		for _, row := range c.state.rows {
			if row.externalID == args[1].Value {
				var pid driver.Value
				if row.providerSandboxID != nil {
					pid = *row.providerSandboxID
				}
				res.rows = append(res.rows, []driver.Value{row.state, pid})
				break
			}
		}
		return res, nil
	case strings.Contains(query, "FROM environment_sandboxes"):
		c.state.mu.Lock()
		snapshot := append([]multiAttemptSandboxRow(nil), c.state.rows...)
		c.state.mu.Unlock()
		var matched []multiAttemptSandboxRow
		for _, row := range snapshot {
			if row.providerSandboxID != nil && strings.Trim(*row.providerSandboxID, " ") != "" && slices.Contains([]string{"creating", "running", "paused", "stopping", "failed"}, row.state) {
				matched = append(matched, row)
			}
		}
		slices.SortFunc(matched, func(a, b multiAttemptSandboxRow) int {
			rank := func(s string) int {
				if s == "failed" {
					return 1
				}
				return 0
			}
			if d := cmp.Compare(rank(a.state), rank(b.state)); d != 0 {
				return d
			}
			if !a.createdAt.Equal(b.createdAt) {
				return cmp.Compare(b.createdAt.UnixNano(), a.createdAt.UnixNano())
			}
			return cmp.Compare(b.uuid, a.uuid)
		})
		res := &multiAttemptStubRows{columns: stubSbxCols}
		for _, row := range matched {
			res.rows = append(res.rows, []driver.Value{
				row.uuid, row.externalID, orgID, wrkID, envID, "env_multi", wrkRowID, "work_multi",
				"e2b", "base", *row.providerSandboxID, row.state, nil, []byte(`{}`), nil, "idle_running", row.createdAt, nil, nil, row.createdAt, row.createdAt, nil, false,
			})
		}
		return res, nil
	case strings.Contains(query, "UPDATE environment_work"), strings.Contains(query, "FROM environment_work"):
		workState := "active"
		if strings.Contains(query, "UPDATE environment_work") {
			workState = "stopped"
		}
		return &multiAttemptStubRows{columns: stubWorkCols, rows: [][]driver.Value{{
			wrkRowID, "work_multi", orgID, wrkID, envID, "env_multi", sesID, "sesn_multi",
			[]byte(`{}`), nil, workState, nil, nil, c.now, c.now, c.now, int64(60),
			c.now, c.now, c.now, c.now, nil, c.now, nil,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected SQL query: %s", query)
	}
}

type multiAttemptStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *multiAttemptStubRows) Columns() []string { return r.columns }
func (r *multiAttemptStubRows) Close() error      { return nil }
func (r *multiAttemptStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestForceStopMultiAttemptCleansLiveFirstAndAllRemaining(t *testing.T) {
	const wrkUUID = "00000000-0000-0000-0000-000000000002"
	now := time.Now().UTC()
	strPtr := func(s string) *string { return &s }

	newRoute := func(t *testing.T, state *multiAttemptStubState, apiURL string, provider *e2bruntime.E2BProvider) func() int {
		t.Helper()
		cfg := config.E2BConfig{
			APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: apiURL, SandboxURL: apiURL,
			RequestTimeout: 2 * time.Second, SandboxTimeout: 20 * time.Second,
		}
		if provider == nil {
			provider = e2bruntime.NewProvider(cfg)
		}
		database := db.NewWithSQLDB(sql.OpenDB(multiAttemptStubConn{now: now, state: state}), nil)
		t.Cleanup(database.Close)
		handler := NewHandler(config.Config{E2B: cfg}, database, nil).WithSandboxKiller(provider)
		router := chi.NewRouter()
		router.Post("/{environment_id}/{work_id}", func(w http.ResponseWriter, r *http.Request) {
			if err := handler.stopWorkRoute(w, r); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		return func() int {
			req := httptest.NewRequest(http.MethodPost, "/env_multi/work_multi", strings.NewReader(`{"force":true}`))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.WithPrincipal(t.Context(), auth.Principal{WorkspaceUUID: wrkUUID}))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec.Code
		}
	}

	newDeleteRoute := func(t *testing.T, state *multiAttemptStubState, onDelete func(string, http.ResponseWriter)) func() int {
		t.Helper()
		api := newEnvTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			onDelete(strings.TrimPrefix(r.URL.Path, "/sandboxes/"), w)
		})
		return newRoute(t, state, api.URL, nil)
	}

	for _, tc := range []struct {
		name string
		rows []multiAttemptSandboxRow
	}{
		{"missing", nil},
		{"null", []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", state: "failed", createdAt: now}}},
		{"empty", []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr(""), state: "failed", createdAt: now}}},
		{"stopped", []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr("old"), state: "stopped", createdAt: now}}},
	} {
		t.Run("noop_"+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			stop := newDeleteRoute(t, &multiAttemptStubState{rows: tc.rows}, func(_ string, w http.ResponseWriter) { calls.Add(1); w.WriteHeader(204) })
			if code := stop(); code != 200 || calls.Load() != 0 {
				t.Fatalf("code=%d calls=%d", code, calls.Load())
			}
		})
	}

	for _, tc := range []struct {
		name      string
		delta     time.Duration
		withLive  bool
		wantOrder []string
	}{
		{"single", 0, false, []string{"old"}},
		{"normal", 6 * time.Second, true, []string{"live", "old"}},
		{"tie", 0, true, []string{"live", "old"}},
		{"skew", -time.Second, true, []string{"live", "old"}},
	} {
		t.Run("multi_"+tc.name, func(t *testing.T) {
			rows := []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr("old"), state: "failed", createdAt: now}}
			if tc.withLive {
				rows = append(rows, multiAttemptSandboxRow{uuid: "00000000-0000-0000-0000-000000000008", externalID: "row_live", providerSandboxID: strPtr("live"), state: "running", createdAt: now.Add(tc.delta)})
			}
			state := &multiAttemptStubState{rows: rows}
			var mu sync.Mutex
			var order []string
			stop := newDeleteRoute(t, state, func(id string, w http.ResponseWriter) {
				mu.Lock()
				order = append(order, id)
				mu.Unlock()
				w.WriteHeader(204)
			})
			if first, retry := stop(), stop(); first != 200 || retry != 200 || !slices.Equal(order, tc.wantOrder) {
				t.Fatalf("first=%d retry=%d order=%v want=%v", first, retry, order, tc.wantOrder)
			}
			for _, row := range state.rows {
				if row.state != "stopped" {
					t.Fatalf("row %s state=%q", row.externalID, row.state)
				}
			}
		})
	}

	t.Run("bounded_pass_stops_without_duplicate_delete_when_row_stays_stopping", func(t *testing.T) {
		state := &multiAttemptStubState{
			rows:         []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_arch", providerSandboxID: strPtr("arch"), state: "running", createdAt: now}},
			keepStopping: true,
		}
		var calls atomic.Int32
		stop := newDeleteRoute(t, state, func(_ string, w http.ResponseWriter) { calls.Add(1); w.WriteHeader(204) })
		if code := stop(); code == 200 || calls.Load() != 1 {
			t.Fatalf("code=%d calls=%d", code, calls.Load())
		}
	})

	for _, tc := range []struct {
		name, id  string
		withLive  bool
		wantCalls int32
	}{
		{"spaces", "   ", false, 0}, {"tab", "\t", false, 0}, {"newline", "\n", false, 0}, {"nbsp", "\u00a0", false, 0},
		{"tab_live", "\t", true, 1}, {"newline_live", "\n", true, 1}, {"nbsp_live", "\u00a0", true, 1},
	} {
		t.Run("blank_"+tc.name, func(t *testing.T) {
			rows := []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_blank", providerSandboxID: strPtr(tc.id), state: "failed", createdAt: now}}
			if tc.withLive {
				rows = append(rows, multiAttemptSandboxRow{uuid: "00000000-0000-0000-0000-000000000008", externalID: "row_live", providerSandboxID: strPtr("live"), state: "running", createdAt: now.Add(time.Second)})
			}
			var calls atomic.Int32
			stop := newDeleteRoute(t, &multiAttemptStubState{rows: rows}, func(id string, w http.ResponseWriter) {
				if id != "live" {
					t.Errorf("unexpected DELETE for %q", id)
				}
				calls.Add(1)
				w.WriteHeader(204)
			})
			if first, retry := stop(), stop(); first != 200 || retry != 200 || calls.Load() != tc.wantCalls {
				t.Fatalf("first=%d retry=%d calls=%d", first, retry, calls.Load())
			}
		})
	}

	for _, deleteStatus := range []int{http.StatusNoContent, http.StatusNotFound} {
		t.Run(fmt.Sprintf("converges_after_uncertain_connect_%d", deleteStatus), func(t *testing.T) {
			var connects, deletes, pauses atomic.Int32
			api := newEnvTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_unc/connect":
					connects.Add(1)
					http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_unc/pause":
					pauses.Add(1)
					w.WriteHeader(204)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_unc":
					deletes.Add(1)
					w.WriteHeader(deleteStatus)
				default:
					http.NotFound(w, r)
				}
			})
			provider := e2bruntime.NewProvider(config.E2BConfig{
				APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: api.URL, SandboxURL: api.URL,
				RequestTimeout: 2 * time.Second, SandboxTimeout: 20 * time.Second,
			})
			if provider.SetTimeout(t.Context(), "sbx_unc", 0) == nil || provider.Pause(t.Context(), "sbx_unc") == nil || pauses.Load() != 0 {
				t.Fatal("expected uncertain pause block")
			}
			state := &multiAttemptStubState{rows: []multiAttemptSandboxRow{{
				uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_unc", providerSandboxID: strPtr("sbx_unc"), state: "running", createdAt: now,
			}}}
			stop := newRoute(t, state, api.URL, provider)
			if code := stop(); code != 200 || connects.Load() != 1 || deletes.Load() != 1 || state.rows[0].state != "stopped" {
				t.Fatalf("code=%d c=%d d=%d state=%q", code, connects.Load(), deletes.Load(), state.rows[0].state)
			}
			if err := provider.Pause(t.Context(), "sbx_unc"); err != nil || pauses.Load() != 1 {
				t.Fatalf("Pause() after Kill = (%v, pauses=%d)", err, pauses.Load())
			}
		})
	}
}
