package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

type forceStopStubState struct {
	runnerStopped     atomic.Bool
	mu                sync.Mutex
	sandboxState      string
	providerSandboxID string
	emptyProviderID   bool
	missingRow        bool
	lastError         string
	onFindActive      func()
}

func (s *forceStopStubState) setSandboxState(state string) {
	s.mu.Lock()
	s.sandboxState = state
	s.mu.Unlock()
}

func (s *forceStopStubState) getSandboxState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandboxState
}

func (s *forceStopStubState) currentProviderIDLocked() string {
	if s.emptyProviderID {
		return ""
	}
	if s.providerSandboxID != "" {
		return s.providerSandboxID
	}
	return "sbx_force"
}

func (s *forceStopStubState) execUpdate(query string, args []driver.NamedValue) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case strings.Contains(query, "SET state = 'stopping'"):
		if s.missingRow {
			return 0
		}
		providerID := s.currentProviderIDLocked()
		if len(args) >= 3 {
			if wantID, ok := args[2].Value.(string); ok && wantID != providerID {
				return 0
			}
		}
		allowFailed := strings.Contains(query, "'creating', 'running', 'stopping', 'failed'")
		switch s.sandboxState {
		case "creating", "running", "stopping":
			s.sandboxState = "stopping"
			s.lastError = ""
			return 1
		case "failed":
			if !allowFailed {
				return 0
			}
			s.sandboxState = "stopping"
			s.lastError = ""
			return 1
		default:
			return 0
		}
	case strings.Contains(query, "SET last_error =") && strings.Contains(query, "state = 'stopping'"):
		if s.missingRow || s.sandboxState != "stopping" {
			return 0
		}
		if len(args) >= 4 {
			if wantID, ok := args[3].Value.(string); ok && wantID != s.currentProviderIDLocked() {
				return 0
			}
		}
		if len(args) > 0 {
			if value, ok := args[0].Value.(string); ok {
				s.lastError = value
			}
		}
		return 1
	default:
		for _, arg := range args {
			if value, ok := arg.Value.(string); ok {
				switch value {
				case "creating", "running", "stopping", "stopped", "failed":
					s.sandboxState = value
				}
			}
		}
		return 1
	}
}

type forceStopStubConnector struct {
	now   time.Time
	state *forceStopStubState
}

func (c forceStopStubConnector) Connect(context.Context) (driver.Conn, error) {
	return forceStopStubConn{now: c.now, state: c.state}, nil
}

func (c forceStopStubConnector) Driver() driver.Driver {
	return forceStopStubDriver{}
}

type forceStopStubDriver struct{}

func (forceStopStubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub driver requires sql.OpenDB")
}

type forceStopStubConn struct {
	now   time.Time
	state *forceStopStubState
}

func (forceStopStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}

func (forceStopStubConn) Close() error {
	return nil
}

func (forceStopStubConn) Begin() (driver.Tx, error) {
	return forceStopStubTx{}, nil
}

func (forceStopStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return forceStopStubTx{}, nil
}

type forceStopStubTx struct{}

func (forceStopStubTx) Commit() error {
	return nil
}

func (forceStopStubTx) Rollback() error {
	return nil
}

func (c forceStopStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.state != nil && strings.Contains(query, "UPDATE environment_sandboxes") {
		return driver.RowsAffected(c.state.execUpdate(query, args)), nil
	}
	return driver.RowsAffected(1), nil
}

func (c forceStopStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	const (
		orgUUID  = "00000000-0000-0000-0000-000000000001"
		wrkUUID  = "00000000-0000-0000-0000-000000000002"
		keyUUID  = "00000000-0000-0000-0000-000000000003"
		envUUID  = "00000000-0000-0000-0000-000000000004"
		workUUID = "00000000-0000-0000-0000-000000000005"
		sesUUID  = "00000000-0000-0000-0000-000000000006"
		sbxUUID  = "00000000-0000-0000-0000-000000000007"
	)
	switch {
	case strings.Contains(query, "FROM api_keys"):
		return &forceStopStubRows{
			columns: []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "workspace_external_id", "workspace_archived_at", "runtime_user_uuid"},
			rows:    [][]driver.Value{{keyUUID, "apikey_test", orgUUID, wrkUUID, "wrk_test", nil, ""}},
		}, nil
	case strings.Contains(query, "FROM environments"):
		return &forceStopStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid",
				"name", "description", "config", "metadata", "scope", "provider",
				"resolved_template", "resolved_build_job_id", "resolved_packages", "build_job_id",
				"created_at", "updated_at", "archived_at", "deleted_at",
			},
			rows: [][]driver.Value{{
				envUUID, "env_force", orgUUID, wrkUUID, keyUUID,
				"force-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
				"base", nil, []byte(`{}`), nil,
				c.now, c.now, nil, nil,
			}},
		}, nil
	case strings.Contains(query, "FOR UPDATE OF s"):
		return &forceStopStubRows{
			columns: []string{"uuid"},
			rows:    [][]driver.Value{{sesUUID}},
		}, nil
	case strings.Contains(query, "SELECT state, provider_sandbox_id") && strings.Contains(query, "FROM environment_sandboxes"):
		res := &forceStopStubRows{columns: []string{"state", "provider_sandbox_id"}}
		if c.state != nil {
			c.state.mu.Lock()
			if !c.state.missingRow {
				var providerID driver.Value
				if id := c.state.currentProviderIDLocked(); id != "" {
					providerID = id
				}
				res.rows = [][]driver.Value{{c.state.sandboxState, providerID}}
			}
			c.state.mu.Unlock()
		} else {
			res.rows = [][]driver.Value{{"running", "sbx_force"}}
		}
		return res, nil
	case strings.Contains(query, "FROM environment_sandboxes"):
		state := "running"
		providerID := "sbx_force"
		missing := false
		var hook func()
		if c.state != nil {
			c.state.mu.Lock()
			state = c.state.sandboxState
			providerID = c.state.currentProviderIDLocked()
			missing = c.state.missingRow
			hook = c.state.onFindActive
			c.state.mu.Unlock()
		}
		res := &forceStopStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "work_uuid", "work_external_id",
				"provider", "template", "provider_sandbox_id", "state", "metadata",
				"last_error", "created_at", "updated_at", "stopped_at",
			},
		}
		allowFailed := strings.Contains(query, "'creating', 'running', 'stopping', 'failed'")
		stateMatch := !strings.Contains(query, "'creating', 'running', 'stopping'") ||
			state == "creating" || state == "running" || state == "stopping" || (allowFailed && state == "failed")
		if !missing && providerID != "" && stateMatch {
			res.rows = [][]driver.Value{{
				sbxUUID, "esbx_force", orgUUID, wrkUUID,
				envUUID, "env_force", workUUID, "work_force",
				"e2b", "base", providerID, state, []byte(`{}`),
				nil, c.now, c.now, nil,
			}}
		}
		if hook != nil && len(res.rows) > 0 {
			hook()
		}
		return res, nil
	case strings.Contains(query, "UPDATE environment_work"):
		return &forceStopStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "session_uuid", "session_external_id",
				"metadata", "secret", "state", "claimed_by_worker_id", "claim_expires_at",
				"acknowledged_at", "started_at", "latest_heartbeat_at", "heartbeat_ttl_seconds",
				"stop_requested_at", "stopped_at", "created_at", "updated_at", "deleted_at",
				"queued_at", "trace_parent",
			},
			rows: [][]driver.Value{{
				workUUID, "work_force", orgUUID, wrkUUID,
				envUUID, "env_force", sesUUID, "sesn_force",
				[]byte(`{}`), nil, "stopped", nil, nil,
				c.now, c.now, c.now, int64(60),
				c.now, c.now, c.now, c.now, nil,
				c.now, nil,
			}},
		}, nil
	case strings.Contains(query, "FROM environment_work"):
		workState := "active"
		if c.state != nil && c.state.runnerStopped.Load() {
			workState = "stopped"
		}
		return &forceStopStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "session_uuid", "session_external_id",
				"metadata", "secret", "state", "claimed_by_worker_id", "claim_expires_at",
				"acknowledged_at", "started_at", "latest_heartbeat_at", "heartbeat_ttl_seconds",
				"stop_requested_at", "stopped_at", "created_at", "updated_at", "deleted_at",
				"queued_at", "trace_parent",
			},
			rows: [][]driver.Value{{
				workUUID, "work_force", orgUUID, wrkUUID,
				envUUID, "env_force", sesUUID, "sesn_force",
				[]byte(`{}`), nil, workState, nil, nil,
				c.now, c.now, c.now, int64(60),
				nil, nil, c.now, c.now, nil,
				c.now, nil,
			}},
		}, nil
	default:
		return nil, fmt.Errorf("unexpected SQL query: %s", query)
	}
}

type forceStopStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *forceStopStubRows) Columns() []string {
	return r.columns
}

func (r *forceStopStubRows) Close() error {
	return nil
}

func (r *forceStopStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestEnvironmentWorkForceStopRouteInvalidatesSharedProvider(t *testing.T) {
	exerciseForceStop(t, forceStopModeSuccess)
}

func TestEnvironmentWorkForceStopConvergesAfterPartialConnectResponse(t *testing.T) {
	exerciseForceStop(t, forceStopModePartial)
}

func TestEnvironmentWorkForceStopConcurrentOverlapDoesNotReopenStopped(t *testing.T) {
	exerciseForceStop(t, forceStopModeConcurrentOverlap)
}

type forceStopTestMode int

const (
	forceStopModeSuccess forceStopTestMode = iota
	forceStopModePartial
	forceStopModeConcurrentOverlap
)

func exerciseForceStop(t *testing.T, mode forceStopTestMode) {
	t.Helper()
	for _, wiring := range []string{"explicit_killer", "timeout_extender_fallback"} {
		t.Run(wiring, func(t *testing.T) {
			var envdStarts atomic.Int32
			var deletes atomic.Int32
			deleteEntered := make(chan struct{})
			releaseDelete := make(chan struct{})
			envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				envdStarts.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer envd.Close()

			connectEntered := make(chan struct{})
			releaseConnect := make(chan struct{})
			e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
					_, _ = io.Copy(io.Discard, r.Body)
					close(connectEntered)
					select {
					case <-r.Context().Done():
						return
					case <-releaseConnect:
					}
					if mode == forceStopModePartial {
						conn, buf, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_, _ = fmt.Fprint(buf, "HTTP/1.1 20")
						_ = buf.Flush()
						_ = conn.Close()
						return
					}
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
					if mode == forceStopModeConcurrentOverlap && deletes.Add(1) == 1 {
						close(deleteEntered)
						<-releaseDelete
						http.Error(w, `{"message":"gateway"}`, http.StatusServiceUnavailable)
						return
					}
					if mode != forceStopModeConcurrentOverlap {
						deletes.Add(1)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer e2bAPI.Close()

			stubState := &forceStopStubState{sandboxState: "running"}
			_, sharedProvider, sendForceStop := newForceStopTestServer(t, e2bAPI.URL, stubState, wiring == "explicit_killer")

			connectDone := make(chan error, 1)
			go func() {
				connectDone <- sharedProvider.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil)
			}()
			<-connectEntered

			var rec *httptest.ResponseRecorder
			stopDone := make(chan struct{})
			go func() {
				defer close(stopDone)
				rec = sendForceStop()
			}()
			if cmdErr := <-connectDone; cmdErr == nil {
				close(releaseConnect)
				t.Fatal("in-flight StartBackgroundCommand() succeeded after HTTP force-stop")
			}
			close(releaseConnect)
			if mode == forceStopModeConcurrentOverlap {
				<-deleteEntered
				winner := sendForceStop()
				confirmed := stubState.getSandboxState()
				close(releaseDelete)
				<-stopDone
				final := stubState.getSandboxState()
				third := sendForceStop()
				if winner.Code != http.StatusOK || confirmed != "stopped" || rec.Code == http.StatusOK || final != "stopped" || third.Code != http.StatusOK || deletes.Load() != 2 {
					t.Fatalf("overlap: winner=%d confirmed=%q late=%d final=%q third=%d deletes=%d", winner.Code, confirmed, rec.Code, final, third.Code, deletes.Load())
				}
				if envdStarts.Load() != 0 {
					t.Fatalf("envd Start calls after force-stop = %d, want 0", envdStarts.Load())
				}
				return
			}
			<-stopDone

			if mode == forceStopModePartial {
				retryRec := sendForceStop()
				if rec.Code != http.StatusOK || retryRec.Code != http.StatusOK || deletes.Load() != 1 || stubState.getSandboxState() != "stopped" {
					t.Fatalf("partial connect force-stop/retry: first=%d retry=%d state=%q deletes=%d", rec.Code, retryRec.Code, stubState.getSandboxState(), deletes.Load())
				}
			} else {
				if rec.Code != http.StatusOK {
					t.Fatalf("force-stop status = %d body = %s, want 200", rec.Code, rec.Body.String())
				}
				if deletes.Load() != 1 || stubState.getSandboxState() != "stopped" {
					t.Fatalf("DELETE calls = %d state = %q, want 1/stopped", deletes.Load(), stubState.getSandboxState())
				}
			}
			if envdStarts.Load() != 0 {
				t.Fatalf("envd Start calls after force-stop = %d, want 0", envdStarts.Load())
			}
		})
	}
}

func newForceStopTestServer(t *testing.T, e2bURL string, stubState *forceStopStubState, explicitKiller bool) (*db.DB, *e2bruntime.E2BProvider, func() *httptest.ResponseRecorder) {
	t.Helper()
	e2bCfg := config.E2BConfig{
		APIKey:         "e2b_0000000000000000000000000000000000000000",
		APIURL:         e2bURL,
		SandboxURL:     e2bURL,
		RequestTimeout: 2 * time.Second,
		SandboxTimeout: 20 * time.Second,
	}
	sharedProvider := e2bruntime.NewProvider(e2bCfg)
	sqlDB := sql.OpenDB(forceStopStubConnector{now: time.Now().UTC(), state: stubState})
	database := db.NewWithSQLDB(sqlDB, nil)
	t.Cleanup(database.Close)

	credentials, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create code session credentials: %v", err)
	}
	filestoreCredentials, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("create filestore credentials: %v", err)
	}
	deps := ServerDeps{
		Config:                 config.Config{E2B: e2bCfg},
		DB:                     database,
		CodeSessionCredentials: credentials,
		FilestoreCredentials:   filestoreCredentials,
		SandboxTimeoutExtender: sharedProvider,
	}
	if explicitKiller {
		deps.SandboxKiller = sharedProvider
	}
	server := NewServer(deps)
	sendForceStop := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/environments/env_force/work/work_force/stop", strings.NewReader(`{"force":true}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "sk-ant-force-stop-test")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
	return database, sharedProvider, sendForceStop
}

func TestEnvironmentWorkForceStopLostClaim(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(t *testing.T, state *forceStopStubState)
		wantState   string
		wantOK      bool
		wantDeletes int32
	}{
		{
			name: "confirmed_stopped",
			mutate: func(_ *testing.T, state *forceStopStubState) {
				state.setSandboxState("stopped")
			},
			wantState: "stopped",
			wantOK:    true,
		},
		{
			name: "stopped_with_different_provider_id",
			mutate: func(_ *testing.T, state *forceStopStubState) {
				state.mu.Lock()
				state.sandboxState = "stopped"
				state.providerSandboxID = "sbx_other"
				state.mu.Unlock()
			},
			wantState: "stopped",
		},
		{
			name: "running_with_different_provider_id",
			mutate: func(_ *testing.T, state *forceStopStubState) {
				state.mu.Lock()
				state.sandboxState = "running"
				state.providerSandboxID = "sbx_other"
				state.mu.Unlock()
			},
			wantState: "running",
		},
		{
			name: "missing_sandbox_row",
			mutate: func(_ *testing.T, state *forceStopStubState) {
				state.mu.Lock()
				state.sandboxState = "failed"
				state.missingRow = true
				state.mu.Unlock()
			},
			wantState: "failed",
		},
		{
			name: "unexpected_state",
			mutate: func(_ *testing.T, state *forceStopStubState) {
				state.setSandboxState("archived")
			},
			wantState: "archived",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer e2bAPI.Close()

			stubState := &forceStopStubState{sandboxState: "creating"}
			_, _, sendForceStop := newForceStopTestServer(t, e2bAPI.URL, stubState, true)
			stubState.onFindActive = func() {
				tc.mutate(t, stubState)
			}
			rec := sendForceStop()
			if (rec.Code == http.StatusOK) != tc.wantOK || stubState.getSandboxState() != tc.wantState || deletes.Load() != tc.wantDeletes {
				t.Fatalf("case=%s status=%d state=%q deletes=%d, want ok=%t state=%q deletes=%d", tc.name, rec.Code, stubState.getSandboxState(), deletes.Load(), tc.wantOK, tc.wantState, tc.wantDeletes)
			}
		})
	}
}

func TestEnvironmentWorkForceStopRetriesUnconfirmedFailedSandbox(t *testing.T) {
	t.Run("recovers_after_runner_failed_cleanup", func(t *testing.T) {
		var deletes atomic.Int32
		e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && deletes.Add(1) > 1 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer e2bAPI.Close()

		stubState := &forceStopStubState{sandboxState: "creating"}
		var cleanupFailed atomic.Bool
		database, sharedProvider, sendForceStop := newForceStopTestServer(t, e2bAPI.URL, stubState, true)
		stubState.onFindActive = func() {
			now := time.Now().UTC()
			id := "sbx_force"
			msg := "preparation failed"
			if err := database.UpdateEnvironmentSandboxState(t.Context(), "00000000-0000-0000-0000-000000000002", "esbx_force", "failed", &id, &msg, &now); err != nil {
				t.Error(err)
			}
			if _, err := database.StopEnvironmentWork(t.Context(), "00000000-0000-0000-0000-000000000002", "env_force", "work_force", true); err != nil {
				t.Error(err)
			}
			stubState.runnerStopped.Store(true)
			cleanupFailed.Store(sharedProvider.Kill(t.Context(), id) != nil)
		}

		first := sendForceStop()
		stubState.mu.Lock()
		stubState.onFindActive = nil
		stubState.mu.Unlock()
		retry := sendForceStop()
		if !cleanupFailed.Load() || first.Code != http.StatusOK || retry.Code != http.StatusOK || deletes.Load() != 2 || stubState.getSandboxState() != "stopped" {
			t.Fatalf("cleanupFailed=%t first=%d retry=%d deletes=%d state=%q, want true/200/200/2/stopped", cleanupFailed.Load(), first.Code, retry.Code, deletes.Load(), stubState.getSandboxState())
		}
	})

	t.Run("retries_503_until_provider_confirms_then_skips_further_deletes", func(t *testing.T) {
		var deletes atomic.Int32
		e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && deletes.Add(1) >= 4 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer e2bAPI.Close()

		stubState := &forceStopStubState{sandboxState: "creating"}
		var cleanupFailed atomic.Bool
		database, sharedProvider, sendForceStop := newForceStopTestServer(t, e2bAPI.URL, stubState, true)
		stubState.onFindActive = func() {
			now := time.Now().UTC()
			id := "sbx_force"
			msg := "preparation failed"
			if err := database.UpdateEnvironmentSandboxState(t.Context(), "00000000-0000-0000-0000-000000000002", "esbx_force", "failed", &id, &msg, &now); err != nil {
				t.Error(err)
			}
			stubState.runnerStopped.Store(true)
			cleanupFailed.Store(sharedProvider.Kill(t.Context(), id) != nil)
		}

		first := sendForceStop()
		stubState.mu.Lock()
		stubState.onFindActive = nil
		stubState.mu.Unlock()
		second := sendForceStop()
		third := sendForceStop()
		fourth := sendForceStop()
		if !cleanupFailed.Load() || first.Code == http.StatusOK || second.Code == http.StatusOK || third.Code != http.StatusOK || fourth.Code != http.StatusOK || deletes.Load() != 4 || stubState.getSandboxState() != "stopped" {
			t.Fatalf("cleanupFailed=%t codes=[%d,%d,%d,%d] deletes=%d state=%q, want true/[500,500,200,200]/4/stopped", cleanupFailed.Load(), first.Code, second.Code, third.Code, fourth.Code, deletes.Load(), stubState.getSandboxState())
		}
	})

	t.Run("failed_without_provider_id_returns_200_with_zero_deletes", func(t *testing.T) {
		var deletes atomic.Int32
		e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				deletes.Add(1)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer e2bAPI.Close()

		stubState := &forceStopStubState{sandboxState: "failed", emptyProviderID: true}
		_, _, sendForceStop := newForceStopTestServer(t, e2bAPI.URL, stubState, true)
		rec := sendForceStop()
		if rec.Code != http.StatusOK || deletes.Load() != 0 || stubState.getSandboxState() != "failed" {
			t.Fatalf("no provider id: status=%d deletes=%d state=%q, want 200/0/failed", rec.Code, deletes.Load(), stubState.getSandboxState())
		}
	})
}

func TestEnvironmentWorkForceStopRejectsUnconfirmedControlResponses(t *testing.T) {
	modes := []string{
		"delete_redirect",
		"delete_202",
		"delete_200",
		"pause_redirect",
		"pause_202",
		"pause_200",
		"pause_409_info_redirect",
		"pause_409_info_202",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			var deletes, connects, pauses, otherHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/connect"):
					connects.Add(1)
					w.WriteHeader(http.StatusGatewayTimeout)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
					deletes.Add(1)
					switch mode {
					case "delete_202":
						w.WriteHeader(http.StatusAccepted)
					case "delete_200":
						w.WriteHeader(http.StatusOK)
					default:
						w.Header().Set("Location", "/other")
						w.WriteHeader(http.StatusFound)
					}
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/pause":
					pauses.Add(1)
					switch mode {
					case "pause_202":
						w.WriteHeader(http.StatusAccepted)
					case "pause_200":
						w.WriteHeader(http.StatusOK)
					case "pause_redirect":
						w.Header().Set("Location", "/other")
						w.WriteHeader(http.StatusFound)
					case "pause_409_info_redirect", "pause_409_info_202":
						w.WriteHeader(http.StatusConflict)
					default:
						w.WriteHeader(http.StatusNoContent)
					}
				case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx_force":
					if mode == "pause_409_info_redirect" {
						w.Header().Set("Location", "/other")
						w.WriteHeader(http.StatusFound)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_force","state":"paused"}`)
				case r.URL.Path == "/other":
					otherHits.Add(1)
					if mode == "delete_redirect" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprint(w, `{"sandboxID":"sbx_force","state":"paused"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()

			stubState := &forceStopStubState{sandboxState: "failed"}
			_, provider, sendForceStop := newForceStopTestServer(t, srv.URL, stubState, true)
			ctx := t.Context()
			if strings.HasPrefix(mode, "pause_") {
				if err := provider.Pause(ctx, "sbx_force"); err == nil || otherHits.Load() != 0 {
					t.Fatalf("mode=%s Pause()=(%v, otherHits=%d), want error and 0 redirect follows", mode, err, otherHits.Load())
				}
				return
			}
			if err := provider.SetTimeout(ctx, "sbx_force", 0); err == nil {
				t.Fatal("initial 504 SetTimeout() succeeded, want error")
			}
			if err := provider.Pause(ctx, "sbx_force"); err == nil || pauses.Load() != 0 {
				t.Fatalf("guard Pause()=(%v, pauses=%d), want error/0", err, pauses.Load())
			}
			first, retry := sendForceStop(), sendForceStop()
			pauseErr := provider.Pause(ctx, "sbx_force")
			if first.Code == http.StatusOK || retry.Code == http.StatusOK || pauseErr == nil || stubState.getSandboxState() != "stopping" || deletes.Load() != 2 || pauses.Load() != 0 || otherHits.Load() != 0 || connects.Load() != 1 {
				t.Fatalf(
					"mode=%s stop=%d retry=%d state=%q connects=%d deletes=%d pauses=%d otherHits=%d pauseErr=%v",
					mode, first.Code, retry.Code, stubState.getSandboxState(), connects.Load(), deletes.Load(), pauses.Load(), otherHits.Load(), pauseErr,
				)
			}
		})
	}
}

func TestEnvironmentWorkForceStopNormalizesTrailingSlashAPIURL(t *testing.T) {
	for _, status := range []int{http.StatusPermanentRedirect, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var hits, malformed atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api//sandboxes/sbx_force":
					malformed.Add(1)
					if status == http.StatusPermanentRedirect {
						w.Header().Set("Location", "/api/sandboxes/sbx_force")
					}
					w.WriteHeader(status)
				case "/api/sandboxes/sbx_force":
					if r.Method != http.MethodDelete {
						t.Errorf("method = %s, want DELETE", r.Method)
					}
					hits.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()

			state := &forceStopStubState{sandboxState: "running"}
			_, _, sendForceStop := newForceStopTestServer(t, srv.URL+"/api/", state, true)
			first, retry := sendForceStop(), sendForceStop()
			if first.Code != http.StatusOK || retry.Code != http.StatusOK || state.getSandboxState() != "stopped" || malformed.Load() != 0 || hits.Load() != 1 {
				t.Fatalf("status=%d first=%d retry=%d state=%q malformed=%d hits=%d, want 200/200/stopped/0/1", status, first.Code, retry.Code, state.getSandboxState(), malformed.Load(), hits.Load())
			}
		})
	}

	for _, raw := range []string{"/", "///"} {
		t.Run("slash_only_"+raw, func(t *testing.T) {
			var fallbackDeletes atomic.Int32
			fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fallbackDeletes.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer fallbackSrv.Close()

			t.Setenv("E2B_API_URL", fallbackSrv.URL+"/other")
			state := &forceStopStubState{sandboxState: "running"}
			_, _, sendForceStop := newForceStopTestServer(t, raw, state, true)
			first, retry := sendForceStop(), sendForceStop()
			if first.Code != http.StatusInternalServerError || retry.Code != http.StatusInternalServerError || state.getSandboxState() != "stopping" || fallbackDeletes.Load() != 0 {
				t.Fatalf("raw=%q first=%d retry=%d state=%q fallbackDeletes=%d, want 500/500/stopping/0", raw, first.Code, retry.Code, state.getSandboxState(), fallbackDeletes.Load())
			}
		})
	}
}
