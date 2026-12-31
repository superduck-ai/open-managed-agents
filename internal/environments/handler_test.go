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

func TestForceStopKillInvalidatesSharedProviderPendingConnect(t *testing.T) {
	var starts atomic.Int32
	var deletes atomic.Int32
	envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		starts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer envd.Close()

	connectEntered := make(chan struct{})
	releaseConnect := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
			close(connectEntered)
			<-releaseConnect
			_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
			deletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	e2bCfg := config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         api.URL,
		SandboxURL:     api.URL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	}
	sharedProvider := e2bruntime.NewProvider(e2bCfg)
	handler := NewHandler(config.Config{E2B: e2bCfg}, nil, nil).WithSandboxKiller(sharedProvider)

	done := make(chan error, 1)
	go func() {
		done <- sharedProvider.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil)
	}()
	<-connectEntered

	killDone := make(chan error, 1)
	go func() {
		killDone <- handler.killProviderSandbox(t.Context(), "sbx_force")
	}()
	if err := <-done; err == nil {
		close(releaseConnect)
		t.Fatal("delayed StartBackgroundCommand() succeeded after force-stop Kill on shared provider")
	}
	close(releaseConnect)
	if err := <-killDone; err != nil {
		t.Fatalf("killProviderSandbox() error = %v", err)
	}
	if deletes.Load() != 1 {
		t.Fatalf("DELETE calls = %d, want 1", deletes.Load())
	}
	if starts.Load() != 0 {
		t.Fatalf("envd Start calls after force-stop = %d, want 0", starts.Load())
	}
}

type multiAttemptSandboxRow struct {
	uuid              string
	externalID        string
	providerSandboxID *string
	state             string
	createdAt         time.Time
}

type multiAttemptStubState struct {
	mu           sync.Mutex
	rows         []multiAttemptSandboxRow
	keepStopping bool
}

type multiAttemptStubConnector struct {
	now   time.Time
	state *multiAttemptStubState
}

func (c multiAttemptStubConnector) Connect(context.Context) (driver.Conn, error) {
	return multiAttemptStubConn{now: c.now, state: c.state}, nil
}

func (c multiAttemptStubConnector) Driver() driver.Driver {
	return multiAttemptStubDriver{}
}

type multiAttemptStubDriver struct{}

func (multiAttemptStubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub driver requires sql.OpenDB")
}

type multiAttemptStubConn struct {
	now   time.Time
	state *multiAttemptStubState
}

func (multiAttemptStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}

func (multiAttemptStubConn) Close() error { return nil }

func (multiAttemptStubConn) Begin() (driver.Tx, error) { return multiAttemptStubTx{}, nil }

func (multiAttemptStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return multiAttemptStubTx{}, nil
}

type multiAttemptStubTx struct{}

func (multiAttemptStubTx) Commit() error { return nil }

func (multiAttemptStubTx) Rollback() error { return nil }

func (c multiAttemptStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !strings.Contains(query, "UPDATE environment_sandboxes") {
		return driver.RowsAffected(1), nil
	}
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	switch {
	case strings.Contains(query, "SET state = 'stopping'"):
		extID, _ := args[1].Value.(string)
		providerID, _ := args[2].Value.(string)
		for i := range c.state.rows {
			row := &c.state.rows[i]
			if row.externalID != extID || row.providerSandboxID == nil || *row.providerSandboxID != providerID {
				continue
			}
			switch row.state {
			case "creating", "running", "stopping", "failed":
				row.state = "stopping"
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "SET last_error =") && strings.Contains(query, "state = 'stopping'"):
		extID, _ := args[2].Value.(string)
		providerID, _ := args[3].Value.(string)
		for i := range c.state.rows {
			row := &c.state.rows[i]
			if row.externalID == extID && row.providerSandboxID != nil && *row.providerSandboxID == providerID && row.state == "stopping" {
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	default:
		extID, _ := args[1].Value.(string)
		nextState, _ := args[2].Value.(string)
		for i := range c.state.rows {
			row := &c.state.rows[i]
			if row.externalID == extID {
				if c.state.keepStopping && nextState == "stopped" {
					row.state = "stopping"
				} else {
					row.state = nextState
				}
				return driver.RowsAffected(1), nil
			}
		}
		return driver.RowsAffected(0), nil
	}
}

func (c multiAttemptStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	const (
		orgUUID  = "00000000-0000-0000-0000-000000000001"
		wrkUUID  = "00000000-0000-0000-0000-000000000002"
		keyUUID  = "00000000-0000-0000-0000-000000000003"
		envUUID  = "00000000-0000-0000-0000-000000000004"
		workUUID = "00000000-0000-0000-0000-000000000005"
		sesUUID  = "00000000-0000-0000-0000-000000000006"
	)
	switch {
	case strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid",
				"name", "description", "config", "metadata", "scope", "provider",
				"resolved_template", "resolved_build_job_id", "resolved_packages", "build_job_id",
				"created_at", "updated_at", "archived_at", "deleted_at",
			},
			rows: [][]driver.Value{{
				envUUID, "env_multi", orgUUID, wrkUUID, keyUUID,
				"multi-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
				"base", nil, []byte(`{}`), nil,
				c.now, c.now, nil, nil,
			}},
		}, nil
	case strings.Contains(query, "FOR UPDATE OF s"):
		return &multiAttemptStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{sesUUID}}}, nil
	case strings.Contains(query, "SELECT state, provider_sandbox_id") && strings.Contains(query, "FROM environment_sandboxes"):
		extID, _ := args[1].Value.(string)
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		res := &multiAttemptStubRows{columns: []string{"state", "provider_sandbox_id"}}
		for _, row := range c.state.rows {
			if row.externalID == extID {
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
		allowFailed := strings.Contains(query, "'creating', 'running', 'stopping', 'failed'")
		liveFirst := strings.Contains(query, "CASE WHEN state IN ('creating', 'running', 'stopping') THEN 0 ELSE 1 END")
		limitOne := strings.Contains(query, "LIMIT 1")
		var matched []multiAttemptSandboxRow
		for _, row := range snapshot {
			if row.providerSandboxID == nil || strings.Trim(*row.providerSandboxID, " ") == "" {
				continue
			}
			switch row.state {
			case "creating", "running", "stopping":
				matched = append(matched, row)
			case "failed":
				if allowFailed {
					matched = append(matched, row)
				}
			}
		}
		slices.SortFunc(matched, func(a, b multiAttemptSandboxRow) int {
			if liveFirst {
				rank := func(s string) int {
					if s == "creating" || s == "running" || s == "stopping" {
						return 0
					}
					return 1
				}
				if d := cmp.Compare(rank(a.state), rank(b.state)); d != 0 {
					return d
				}
			}
			if !a.createdAt.Equal(b.createdAt) {
				if a.createdAt.After(b.createdAt) {
					return -1
				}
				return 1
			}
			return cmp.Compare(b.uuid, a.uuid)
		})
		if limitOne && len(matched) > 1 {
			matched = matched[:1]
		}
		res := &multiAttemptStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "work_uuid", "work_external_id",
				"provider", "template", "provider_sandbox_id", "state", "metadata",
				"last_error", "created_at", "updated_at", "stopped_at",
			},
		}
		for _, row := range matched {
			res.rows = append(res.rows, []driver.Value{
				row.uuid, row.externalID, orgUUID, wrkUUID,
				envUUID, "env_multi", workUUID, "work_multi",
				"e2b", "base", *row.providerSandboxID, row.state, []byte(`{}`),
				nil, row.createdAt, row.createdAt, nil,
			})
		}
		return res, nil
	case strings.Contains(query, "UPDATE environment_work"), strings.Contains(query, "FROM environment_work"):
		workState := "active"
		if strings.Contains(query, "UPDATE environment_work") {
			workState = "stopped"
		}
		return &multiAttemptStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "session_uuid", "session_external_id",
				"metadata", "secret", "state", "claimed_by_worker_id", "claim_expires_at",
				"acknowledged_at", "started_at", "latest_heartbeat_at", "heartbeat_ttl_seconds",
				"stop_requested_at", "stopped_at", "created_at", "updated_at", "deleted_at",
				"queued_at", "trace_parent",
			},
			rows: [][]driver.Value{{
				workUUID, "work_multi", orgUUID, wrkUUID,
				envUUID, "env_multi", sesUUID, "sesn_multi",
				[]byte(`{}`), nil, workState, nil, nil,
				c.now, c.now, c.now, int64(60),
				c.now, c.now, c.now, c.now, nil,
				c.now, nil,
			}},
		}, nil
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

	newRoute := func(t *testing.T, state *multiAttemptStubState, onDelete func(id string, w http.ResponseWriter)) func() int {
		t.Helper()
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				t.Errorf("unexpected method %s", r.Method)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/sandboxes/")
			onDelete(id, w)
		}))
		t.Cleanup(api.Close)

		e2bCfg := config.E2BConfig{
			APIKey:         "e2b_0000000000000000000000000000000000000000",
			APIURL:         api.URL,
			SandboxURL:     api.URL,
			RequestTimeout: 2 * time.Second,
		}
		sqlDB := sql.OpenDB(multiAttemptStubConnector{now: now, state: state})
		database := db.NewWithSQLDB(sqlDB, nil)
		t.Cleanup(database.Close)
		handler := NewHandler(config.Config{E2B: e2bCfg}, database, nil).WithSandboxKiller(e2bruntime.NewProvider(e2bCfg))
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

	for _, mode := range []string{"missing", "null", "empty", "stopped"} {
		t.Run("noop_"+mode, func(t *testing.T) {
			state := &multiAttemptStubState{}
			switch mode {
			case "null":
				state.rows = []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", state: "failed", createdAt: now}}
			case "empty":
				state.rows = []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr(""), state: "failed", createdAt: now}}
			case "stopped":
				state.rows = []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr("old"), state: "stopped", createdAt: now}}
			}
			var calls atomic.Int32
			stop := newRoute(t, state, func(_ string, w http.ResponseWriter) {
				calls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			if code := stop(); code != http.StatusOK || calls.Load() != 0 {
				t.Fatalf("mode=%s code=%d calls=%d, want 200/0", mode, code, calls.Load())
			}
		})
	}

	for _, mode := range []string{"single", "normal", "tie", "skew"} {
		t.Run("multi_"+mode, func(t *testing.T) {
			rows := []multiAttemptSandboxRow{
				{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_old", providerSandboxID: strPtr("old"), state: "failed", createdAt: now},
			}
			if mode != "single" {
				delta := 6 * time.Second
				if mode == "tie" {
					delta = 0
				}
				if mode == "skew" {
					delta = -time.Second
				}
				rows = append(rows, multiAttemptSandboxRow{
					uuid: "00000000-0000-0000-0000-000000000008", externalID: "row_live", providerSandboxID: strPtr("live"), state: "running", createdAt: now.Add(delta),
				})
			}
			state := &multiAttemptStubState{rows: rows}
			var orderMu sync.Mutex
			var deleteOrder []string
			stop := newRoute(t, state, func(id string, w http.ResponseWriter) {
				orderMu.Lock()
				deleteOrder = append(deleteOrder, id)
				orderMu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			})
			first := stop()
			wantOrder := []string{"old"}
			if mode != "single" {
				wantOrder = []string{"live", "old"}
			}
			if first != http.StatusOK || !slices.Equal(deleteOrder, wantOrder) {
				t.Fatalf("mode=%s first=%d order=%v wantOrder=%v rows=%+v", mode, first, deleteOrder, wantOrder, state.rows)
			}
			for _, row := range state.rows {
				if row.state != "stopped" {
					t.Fatalf("mode=%s row %s state=%q, want stopped", mode, row.externalID, row.state)
				}
			}
			if retry := stop(); retry != http.StatusOK || !slices.Equal(deleteOrder, wantOrder) {
				t.Fatalf("mode=%s retry=%d order=%v wantOrder=%v", mode, retry, deleteOrder, wantOrder)
			}
		})
	}

	t.Run("bounded_pass_stops_without_duplicate_delete_when_row_stays_stopping", func(t *testing.T) {
		state := &multiAttemptStubState{
			rows:         []multiAttemptSandboxRow{{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_arch", providerSandboxID: strPtr("arch"), state: "running", createdAt: now}},
			keepStopping: true,
		}
		var calls atomic.Int32
		stop := newRoute(t, state, func(_ string, w http.ResponseWriter) {
			calls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		})
		if code := stop(); code == http.StatusOK || calls.Load() != 1 {
			t.Fatalf("archived stopping row: code=%d calls=%d, want non-200 and 1 delete", code, calls.Load())
		}
	})

	blankCases := []struct {
		name      string
		id        string
		withLive  bool
		wantCalls int32
	}{
		{name: "spaces_only", id: "   "},
		{name: "tab_only", id: "\t"},
		{name: "newline_only", id: "\n"},
		{name: "nbsp_only", id: "\u00a0"},
		{name: "tab_with_live_replacement", id: "\t", withLive: true, wantCalls: 1},
		{name: "newline_with_live_replacement", id: "\n", withLive: true, wantCalls: 1},
		{name: "nbsp_with_live_replacement", id: "\u00a0", withLive: true, wantCalls: 1},
	}
	for _, tc := range blankCases {
		t.Run("blank_"+tc.name, func(t *testing.T) {
			rows := []multiAttemptSandboxRow{
				{uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_blank", providerSandboxID: strPtr(tc.id), state: "failed", createdAt: now},
			}
			if tc.withLive {
				rows = append(rows, multiAttemptSandboxRow{
					uuid: "00000000-0000-0000-0000-000000000008", externalID: "row_live", providerSandboxID: strPtr("live"), state: "running", createdAt: now.Add(time.Second),
				})
			}
			state := &multiAttemptStubState{rows: rows}
			var calls atomic.Int32
			stop := newRoute(t, state, func(id string, w http.ResponseWriter) {
				if id != "live" {
					t.Errorf("unexpected DELETE for blank provider id %q", id)
				}
				calls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			})
			first := stop()
			retry := stop()
			if first != http.StatusOK || retry != http.StatusOK || calls.Load() != tc.wantCalls {
				t.Fatalf("blank=%s first=%d retry=%d calls=%d, want 200/200/%d", tc.name, first, retry, calls.Load(), tc.wantCalls)
			}
		})
	}

	t.Run("force_stop_converges_after_uncertain_connect_without_reconnect", func(t *testing.T) {
		for _, deleteStatus := range []int{http.StatusNoContent, http.StatusNotFound} {
			t.Run(fmt.Sprintf("delete_%d", deleteStatus), func(t *testing.T) {
				var connects, deletes, pauses atomic.Int32
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_uncertain/connect":
						connects.Add(1)
						http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_uncertain/pause":
						pauses.Add(1)
						w.WriteHeader(http.StatusNoContent)
					case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_uncertain":
						deletes.Add(1)
						w.WriteHeader(deleteStatus)
					default:
						http.NotFound(w, r)
					}
				}))
				defer api.Close()

				e2bCfg := config.E2BConfig{
					APIKey:         "e2b_0000000000000000000000000000000000000000",
					APIURL:         api.URL,
					SandboxURL:     api.URL,
					RequestTimeout: 2 * time.Second,
					SandboxTimeout: 20 * time.Second,
				}
				provider := e2bruntime.NewProvider(e2bCfg)
				if err := provider.SetTimeout(t.Context(), "sbx_uncertain", 0); err == nil {
					t.Fatal("SetTimeout(503) succeeded, want error")
				}
				if err := provider.Pause(t.Context(), "sbx_uncertain"); err == nil || pauses.Load() != 0 {
					t.Fatalf("Pause() after 503 = (%v, pauses=%d), want blocked/0", err, pauses.Load())
				}

				state := &multiAttemptStubState{
					rows: []multiAttemptSandboxRow{{
						uuid: "00000000-0000-0000-0000-000000000009", externalID: "row_unc", providerSandboxID: strPtr("sbx_uncertain"), state: "running", createdAt: now,
					}},
				}
				sqlDB := sql.OpenDB(multiAttemptStubConnector{now: now, state: state})
				database := db.NewWithSQLDB(sqlDB, nil)
				defer database.Close()
				handler := NewHandler(config.Config{E2B: e2bCfg}, database, nil).WithSandboxKiller(provider)
				router := chi.NewRouter()
				router.Post("/{environment_id}/{work_id}", func(w http.ResponseWriter, r *http.Request) {
					if err := handler.stopWorkRoute(w, r); err != nil {
						w.WriteHeader(http.StatusInternalServerError)
					}
				})
				req := httptest.NewRequest(http.MethodPost, "/env_multi/work_multi", strings.NewReader(`{"force":true}`))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(auth.WithPrincipal(t.Context(), auth.Principal{WorkspaceUUID: wrkUUID}))
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || connects.Load() != 1 || deletes.Load() != 1 || state.rows[0].state != "stopped" {
					t.Fatalf("code=%d connects=%d deletes=%d state=%q, want 200/1/1/stopped", rec.Code, connects.Load(), deletes.Load(), state.rows[0].state)
				}
				if err := provider.Pause(t.Context(), "sbx_uncertain"); err != nil || pauses.Load() != 1 {
					t.Fatalf("Pause() after Kill cleared uncertain = (%v, pauses=%d), want nil/1", err, pauses.Load())
				}
			})
		}
	})
}
