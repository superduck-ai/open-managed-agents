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
	"slices"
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

func newForceStopHTTPServer(t *testing.T, fn http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	return srv
}

type forceStopStubState struct {
	runnerStopped                   atomic.Bool
	mu                              sync.Mutex
	sandboxState, providerSandboxID string
	emptyProviderID, missingRow     bool
	lastError                       string
	onFindActive                    func()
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
		if s.missingRow || (len(args) >= 3 && args[2].Value != s.currentProviderIDLocked()) || !slices.Contains([]string{"creating", "running", "paused", "stopping", "failed"}, s.sandboxState) {
			return 0
		}
		s.sandboxState, s.lastError = "stopping", ""
		return 1
	case strings.Contains(query, "SET last_error =") && strings.Contains(query, "state = 'stopping'"):
		if s.missingRow || s.sandboxState != "stopping" || (len(args) >= 4 && args[3].Value != s.currentProviderIDLocked()) {
			return 0
		}
		if len(args) > 0 {
			s.lastError, _ = args[0].Value.(string)
		}
		return 1
	default:
		for _, arg := range args {
			if v, ok := arg.Value.(string); ok && slices.Contains([]string{"creating", "running", "stopping", "stopped", "failed"}, v) {
				s.sandboxState = v
			}
		}
		return 1
	}
}

type forceStopStubConn struct {
	now   time.Time
	state *forceStopStubState
}

func (c forceStopStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c forceStopStubConn) Driver() driver.Driver                        { return c }
func (forceStopStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (forceStopStubConn) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("unsupported") }
func (forceStopStubConn) Close() error                                   { return nil }
func (forceStopStubConn) Begin() (driver.Tx, error)                      { return forceStopStubTx{}, nil }
func (forceStopStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return forceStopStubTx{}, nil
}

type forceStopStubTx struct{}

func (forceStopStubTx) Commit() error   { return nil }
func (forceStopStubTx) Rollback() error { return nil }

func (c forceStopStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.state != nil && strings.Contains(query, "UPDATE environment_sandboxes") {
		return driver.RowsAffected(c.state.execUpdate(query, args)), nil
	}
	return driver.RowsAffected(1), nil
}

var (
	fsKeyCols  = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,workspace_external_id,workspace_archived_at,runtime_user_uuid", ",")
	fsEnvCols  = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,name,description,config,metadata,scope,provider,resolved_template,resolved_build_job_id,resolved_packages,build_job_id,created_at,updated_at,archived_at,deleted_at", ",")
	fsSbxCols  = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,stop_reason,metadata,last_error,phase_state,phase_started_at,lease_expires_at,port_protected_until,created_at,updated_at,stopped_at,pause_pending", ",")
	fsWorkCols = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,session_external_id,metadata,secret,state,claimed_by_worker_id,claim_expires_at,acknowledged_at,started_at,latest_heartbeat_at,heartbeat_ttl_seconds,stop_requested_at,stopped_at,created_at,updated_at,deleted_at,queued_at,trace_parent", ",")
)

func (c forceStopStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID, wrkID, keyID  = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
		envID, workID, sesID = "00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005", "00000000-0000-0000-0000-000000000006"
		sbxID                = "00000000-0000-0000-0000-000000000007"
	)
	switch {
	case strings.Contains(query, "FROM api_keys"):
		return &forceStopStubRows{columns: fsKeyCols, rows: [][]driver.Value{{keyID, "apikey_test", orgID, wrkID, "wrk_test", nil, ""}}}, nil
	case strings.Contains(query, "FROM environments"):
		return &forceStopStubRows{columns: fsEnvCols, rows: [][]driver.Value{{
			envID, "env_force", orgID, wrkID, keyID, "force-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
			"base", nil, []byte(`{}`), nil, c.now, c.now, nil, nil,
		}}}, nil
	case strings.Contains(query, "UPDATE environment_sandboxes") && strings.Contains(query, "RETURNING"):
		cols := []string{"prev_state", "prev_phase_state", "prev_phase_started_at", "prev_lease_expires_at", "prev_port_protected_until", "db_now", "state"}
		res := &forceStopStubRows{columns: cols}
		c.state.mu.Lock()
		prev := c.state.sandboxState
		if !c.state.missingRow && len(args) > 0 {
			if next, ok := args[0].Value.(string); ok {
				c.state.sandboxState = next
			}
			res.rows = [][]driver.Value{{prev, "stopping", c.now, nil, nil, c.now, c.state.sandboxState}}
		}
		c.state.mu.Unlock()
		return res, nil
	case strings.Contains(query, "FOR UPDATE OF s"):
		return &forceStopStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{sesID}}}, nil
	case strings.Contains(query, "SELECT state, provider_sandbox_id") && strings.Contains(query, "FROM environment_sandboxes"):
		res := &forceStopStubRows{columns: []string{"state", "provider_sandbox_id"}}
		c.state.mu.Lock()
		if !c.state.missingRow {
			var pid driver.Value
			if id := c.state.currentProviderIDLocked(); id != "" {
				pid = id
			}
			res.rows = [][]driver.Value{{c.state.sandboxState, pid}}
		}
		c.state.mu.Unlock()
		return res, nil
	case strings.Contains(query, "FROM environment_sandboxes"):
		c.state.mu.Lock()
		state, pid, missing, hook := c.state.sandboxState, c.state.currentProviderIDLocked(), c.state.missingRow, c.state.onFindActive
		c.state.mu.Unlock()
		res := &forceStopStubRows{columns: fsSbxCols}
		if !missing && pid != "" && slices.Contains([]string{"creating", "running", "paused", "stopping", "failed"}, state) {
			res.rows = [][]driver.Value{{
				sbxID, "esbx_force", orgID, wrkID, envID, "env_force", workID, "work_force",
				"e2b", "base", pid, state, nil, []byte(`{}`), nil, "idle_running", c.now, nil, nil, c.now, c.now, nil, false,
			}}
		}
		if hook != nil && len(res.rows) > 0 {
			hook()
		}
		return res, nil
	case strings.Contains(query, "UPDATE environment_work"), strings.Contains(query, "FROM environment_work"):
		workState := "active"
		var stopTs driver.Value
		if strings.Contains(query, "UPDATE environment_work") {
			workState, stopTs = "stopped", c.now
		} else if c.state != nil && c.state.runnerStopped.Load() {
			workState = "stopped"
		}
		return &forceStopStubRows{columns: fsWorkCols, rows: [][]driver.Value{{
			workID, "work_force", orgID, wrkID, envID, "env_force", sesID, "sesn_force",
			[]byte(`{}`), nil, workState, nil, nil, c.now, c.now, c.now, int64(60),
			stopTs, stopTs, c.now, c.now, nil, c.now, nil,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected SQL query: %s", query)
	}
}

type forceStopStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *forceStopStubRows) Columns() []string { return r.columns }
func (r *forceStopStubRows) Close() error      { return nil }
func (r *forceStopStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func newForceStopTestServer(t *testing.T, e2bURL string, stubState *forceStopStubState, explicitKiller bool) (*db.DB, *e2bruntime.E2BProvider, func() *httptest.ResponseRecorder) {
	t.Helper()
	e2bCfg := config.E2BConfig{
		APIKey: "e2b_0000000000000000000000000000000000000000", APIURL: e2bURL, SandboxURL: e2bURL,
		RequestTimeout: 2 * time.Second, SandboxTimeout: 20 * time.Second,
	}
	shared := e2bruntime.NewProvider(e2bCfg)
	database := db.NewWithSQLDB(sql.OpenDB(forceStopStubConn{now: time.Now().UTC(), state: stubState}), nil)
	t.Cleanup(database.Close)
	creds, err := codesessions.NewSessionCredentials(config.Config{})
	if err != nil {
		t.Fatalf("code session credentials: %v", err)
	}
	fsCreds, err := filestore.NewTokenCredentials(config.Config{})
	if err != nil {
		t.Fatalf("filestore credentials: %v", err)
	}
	deps := ServerDeps{
		Config: config.Config{E2B: e2bCfg}, DB: database,
		CodeSessionCredentials: creds, FilestoreCredentials: fsCreds, SandboxTimeoutExtender: shared,
	}
	if explicitKiller {
		deps.SandboxKiller = shared
	}
	server := NewServer(deps)
	return database, shared, func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/environments/env_force/work/work_force/stop", strings.NewReader(`{"force":true}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", "sk-ant-force-stop-test")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}
}

func TestEnvironmentWorkForceStopSharedProviderAndOverlap(t *testing.T) {
	for _, mode := range []string{"success", "partial", "overlap"} {
		for _, wiring := range []string{"explicit_killer", "timeout_extender_fallback"} {
			t.Run(mode+"/"+wiring, func(t *testing.T) {
				var envdStarts, deletes atomic.Int32
				delEntered, relDel := make(chan struct{}), make(chan struct{})
				connEntered, relConn := make(chan struct{}), make(chan struct{})
				envd := newForceStopHTTPServer(t, func(w http.ResponseWriter, _ *http.Request) { envdStarts.Add(1); w.WriteHeader(200) })
				e2bAPI := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
						_, _ = io.Copy(io.Discard, r.Body)
						close(connEntered)
						select {
						case <-r.Context().Done():
							return
						case <-relConn:
						}
						if mode == "partial" {
							if conn, buf, err := w.(http.Hijacker).Hijack(); err == nil {
								_, _ = fmt.Fprint(buf, "HTTP/1.1 20")
								_ = buf.Flush()
								_ = conn.Close()
							}
							return
						}
						_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
					case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
						if n := deletes.Add(1); mode == "overlap" && n == 1 {
							close(delEntered)
							<-relDel
							http.Error(w, `{"message":"gw"}`, http.StatusServiceUnavailable)
							return
						}
						w.WriteHeader(http.StatusNoContent)
					default:
						http.NotFound(w, r)
					}
				})
				state := &forceStopStubState{sandboxState: "running"}
				_, shared, send := newForceStopTestServer(t, e2bAPI.URL, state, wiring == "explicit_killer")
				cmdDone := make(chan error, 1)
				go func() { cmdDone <- shared.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil) }()
				<-connEntered
				var rec *httptest.ResponseRecorder
				stopDone := make(chan struct{})
				go func() { defer close(stopDone); rec = send() }()
				if <-cmdDone == nil {
					close(relConn)
					t.Fatal("in-flight command succeeded after force-stop")
				}
				close(relConn)
				if mode == "overlap" {
					<-delEntered
					winner := send()
					confirmed := state.getSandboxState()
					close(relDel)
					<-stopDone
					third := send()
					if winner.Code != 200 || confirmed != "stopped" || rec.Code == 200 || state.getSandboxState() != "stopped" || third.Code != 200 || deletes.Load() != 2 || envdStarts.Load() != 0 {
						t.Fatalf("overlap: w=%d c=%q late=%d f=%q t=%d d=%d s=%d", winner.Code, confirmed, rec.Code, state.getSandboxState(), third.Code, deletes.Load(), envdStarts.Load())
					}
					return
				}
				<-stopDone
				if mode == "partial" {
					if retry := send(); rec.Code != 200 || retry.Code != 200 || deletes.Load() != 1 || state.getSandboxState() != "stopped" || envdStarts.Load() != 0 {
						t.Fatalf("partial: first=%d retry=%d state=%q d=%d s=%d", rec.Code, retry.Code, state.getSandboxState(), deletes.Load(), envdStarts.Load())
					}
					return
				}
				if rec.Code != 200 || deletes.Load() != 1 || state.getSandboxState() != "stopped" || envdStarts.Load() != 0 {
					t.Fatalf("success: code=%d d=%d state=%q s=%d", rec.Code, deletes.Load(), state.getSandboxState(), envdStarts.Load())
				}
			})
		}
	}
}

func TestEnvironmentWorkForceStopLostClaim(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*forceStopStubState)
		wantState string
		wantOK    bool
	}{
		{"confirmed_stopped", func(s *forceStopStubState) { s.sandboxState = "stopped" }, "stopped", true},
		{"stopped_different_id", func(s *forceStopStubState) { s.sandboxState, s.providerSandboxID = "stopped", "sbx_other" }, "stopped", false},
		{"running_different_id", func(s *forceStopStubState) { s.sandboxState, s.providerSandboxID = "running", "sbx_other" }, "running", false},
		{"missing_row", func(s *forceStopStubState) { s.sandboxState, s.missingRow = "failed", true }, "failed", false},
		{"unexpected_state", func(s *forceStopStubState) { s.sandboxState = "archived" }, "archived", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes atomic.Int32
			api := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			state := &forceStopStubState{sandboxState: "creating"}
			_, _, send := newForceStopTestServer(t, api.URL, state, true)
			state.onFindActive = func() { state.mu.Lock(); tc.mutate(state); state.mu.Unlock() }
			if rec := send(); (rec.Code == 200) != tc.wantOK || state.getSandboxState() != tc.wantState || deletes.Load() != 0 {
				t.Fatalf("code=%d state=%q deletes=%d", rec.Code, state.getSandboxState(), deletes.Load())
			}
		})
	}
}

func TestEnvironmentWorkForceStopRetriesUnconfirmedFailedSandbox(t *testing.T) {
	runFailed := func(t *testing.T, succeedAt int32, stopWork bool, attempts int) ([]int, int32, string) {
		t.Helper()
		var deletes atomic.Int32
		api := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && deletes.Add(1) >= succeedAt {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		state := &forceStopStubState{sandboxState: "creating"}
		var cleanupFailed atomic.Bool
		database, shared, send := newForceStopTestServer(t, api.URL, state, true)
		state.onFindActive = func() {
			now, id, msg := time.Now().UTC(), "sbx_force", "preparation failed"
			_ = database.UpdateEnvironmentSandboxState(t.Context(), "00000000-0000-0000-0000-000000000002", "esbx_force", "failed", &id, &msg, &now)
			if stopWork {
				_, _ = database.StopEnvironmentWork(t.Context(), "00000000-0000-0000-0000-000000000002", "env_force", "work_force", true)
			}
			state.runnerStopped.Store(true)
			cleanupFailed.Store(shared.Kill(t.Context(), id) != nil)
		}
		codes := make([]int, attempts)
		for i := range attempts {
			codes[i] = send().Code
			if i == 0 {
				state.mu.Lock()
				state.onFindActive = nil
				state.mu.Unlock()
			}
		}
		if !cleanupFailed.Load() {
			t.Fatal("expected initial cleanup Kill failure")
		}
		return codes, deletes.Load(), state.getSandboxState()
	}

	if codes, d, st := runFailed(t, 2, true, 2); !slices.Equal(codes, []int{200, 200}) || d != 2 || st != "stopped" {
		t.Fatalf("recover: codes=%v d=%d st=%q", codes, d, st)
	}
	if codes, d, st := runFailed(t, 4, false, 4); codes[0] == 200 || codes[1] == 200 || codes[2] != 200 || codes[3] != 200 || d != 4 || st != "stopped" {
		t.Fatalf("retry503: codes=%v d=%d st=%q", codes, d, st)
	}

	var deletes atomic.Int32
	api := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	state := &forceStopStubState{sandboxState: "failed", emptyProviderID: true}
	_, _, send := newForceStopTestServer(t, api.URL, state, true)
	if rec := send(); rec.Code != 200 || deletes.Load() != 0 || state.getSandboxState() != "failed" {
		t.Fatalf("emptyProviderID: code=%d d=%d st=%q", rec.Code, deletes.Load(), state.getSandboxState())
	}
}

func TestEnvironmentWorkForceStopRejectsUnconfirmedDeleteResponses(t *testing.T) {
	for _, tc := range []struct {
		name, loc string
		status    int
	}{
		{"delete_redirect", "/other", http.StatusFound},
		{"delete_202", "", http.StatusAccepted},
		{"delete_200", "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes, connects, pauses, otherHits atomic.Int32
			srv := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/connect"):
					connects.Add(1)
					w.WriteHeader(http.StatusGatewayTimeout)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
					deletes.Add(1)
					if tc.loc != "" {
						w.Header().Set("Location", tc.loc)
					}
					w.WriteHeader(tc.status)
				case r.URL.Path == "/sandboxes/sbx_force/pause":
					pauses.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == "/other":
					otherHits.Add(1)
					w.WriteHeader(http.StatusNotFound)
				default:
					http.NotFound(w, r)
				}
			})
			state := &forceStopStubState{sandboxState: "failed"}
			_, p, send := newForceStopTestServer(t, srv.URL, state, true)
			_ = p.SetTimeout(t.Context(), "sbx_force", 0)
			first, retry := send(), send()
			if first.Code == 200 || retry.Code == 200 || p.Pause(t.Context(), "sbx_force") == nil || state.getSandboxState() != "stopping" || deletes.Load() != 2 || pauses.Load() != 0 || otherHits.Load() != 0 || connects.Load() != 1 {
				t.Fatalf("first=%d retry=%d st=%q c=%d d=%d p=%d o=%d", first.Code, retry.Code, state.getSandboxState(), connects.Load(), deletes.Load(), pauses.Load(), otherHits.Load())
			}
		})
	}
}

func TestEnvironmentWorkForceStopNormalizesTrailingSlashAPIURL(t *testing.T) {
	for _, status := range []int{http.StatusPermanentRedirect, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var hits, malformed atomic.Int32
			srv := newForceStopHTTPServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api//sandboxes/sbx_force":
					malformed.Add(1)
					if status == http.StatusPermanentRedirect {
						w.Header().Set("Location", "/api/sandboxes/sbx_force")
					}
					w.WriteHeader(status)
				case "/api/sandboxes/sbx_force":
					hits.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			state := &forceStopStubState{sandboxState: "running"}
			_, _, send := newForceStopTestServer(t, srv.URL+"/api/", state, true)
			if first, retry := send(), send(); first.Code != 200 || retry.Code != 200 || state.getSandboxState() != "stopped" || malformed.Load() != 0 || hits.Load() != 1 {
				t.Fatalf("first=%d retry=%d st=%q m=%d h=%d", first.Code, retry.Code, state.getSandboxState(), malformed.Load(), hits.Load())
			}
		})
	}

	for _, raw := range []string{"/", "///"} {
		t.Run("slash_only_"+raw, func(t *testing.T) {
			var fallbackDeletes atomic.Int32
			fallbackSrv := newForceStopHTTPServer(t, func(w http.ResponseWriter, _ *http.Request) { fallbackDeletes.Add(1); w.WriteHeader(204) })
			t.Setenv("E2B_API_URL", fallbackSrv.URL+"/other")
			state := &forceStopStubState{sandboxState: "running"}
			_, _, send := newForceStopTestServer(t, raw, state, true)
			if first, retry := send(), send(); first.Code != 500 || retry.Code != 500 || state.getSandboxState() != "stopping" || fallbackDeletes.Load() != 0 {
				t.Fatalf("raw=%q first=%d retry=%d st=%q fb=%d", raw, first.Code, retry.Code, state.getSandboxState(), fallbackDeletes.Load())
			}
		})
	}
}
