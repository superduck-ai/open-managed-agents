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
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

type forceStopStubConnector struct {
	now time.Time
}

func (c forceStopStubConnector) Connect(context.Context) (driver.Conn, error) {
	return forceStopStubConn{now: c.now}, nil
}

func (c forceStopStubConnector) Driver() driver.Driver {
	return forceStopStubDriver{}
}

type forceStopStubDriver struct{}

func (forceStopStubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub driver requires sql.OpenDB")
}

type forceStopStubConn struct {
	now time.Time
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

func (forceStopStubConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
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
	case strings.Contains(query, "FROM environment_sandboxes"):
		return &forceStopStubRows{
			columns: []string{
				"uuid", "external_id", "organization_uuid", "workspace_uuid",
				"environment_uuid", "environment_external_id", "work_uuid", "work_external_id",
				"provider", "template", "provider_sandbox_id", "state", "metadata",
				"last_error", "created_at", "updated_at", "stopped_at",
			},
			rows: [][]driver.Value{{
				sbxUUID, "esbx_force", orgUUID, wrkUUID,
				envUUID, "env_force", workUUID, "work_force",
				"e2b", "base", "sbx_force", "running", []byte(`{}`),
				nil, c.now, c.now, nil,
			}},
		}, nil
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
				[]byte(`{}`), nil, "active", nil, nil,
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
	for _, wiring := range []string{"explicit_killer", "timeout_extender_fallback"} {
		t.Run(wiring, func(t *testing.T) {
			var envdStarts atomic.Int32
			var deletes atomic.Int32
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
					_, _ = fmt.Fprintf(w, `{"sandboxID":"sbx_force","envdURL":%q}`, envd.URL)
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer e2bAPI.Close()

			e2bCfg := config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         e2bAPI.URL,
				SandboxURL:     e2bAPI.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 20 * time.Second,
			}
			sharedProvider := e2bruntime.NewProvider(e2bCfg)

			sqlDB := sql.OpenDB(forceStopStubConnector{now: time.Now().UTC()})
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
			if wiring == "explicit_killer" {
				deps.SandboxKiller = sharedProvider
			}
			server := NewServer(deps)

			connectDone := make(chan error, 1)
			go func() {
				connectDone <- sharedProvider.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil)
			}()
			<-connectEntered

			req := httptest.NewRequest(http.MethodPost, "/v1/environments/env_force/work/work_force/stop", strings.NewReader(`{"force":true}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "sk-ant-force-stop-test")
			rec := httptest.NewRecorder()
			stopDone := make(chan struct{})
			go func() {
				defer close(stopDone)
				server.ServeHTTP(rec, req)
			}()
			if cmdErr := <-connectDone; cmdErr == nil {
				close(releaseConnect)
				t.Fatal("in-flight StartBackgroundCommand() succeeded after HTTP force-stop")
			}
			close(releaseConnect)
			<-stopDone

			if rec.Code != http.StatusOK {
				t.Fatalf("force-stop status = %d body = %s, want 200", rec.Code, rec.Body.String())
			}
			if deletes.Load() != 1 {
				t.Fatalf("DELETE /sandboxes/sbx_force calls = %d, want 1", deletes.Load())
			}
			if envdStarts.Load() != 0 {
				t.Fatalf("envd Start calls after force-stop = %d, want 0", envdStarts.Load())
			}
		})
	}
}

func TestEnvironmentWorkForceStopRejectsPartialConnectResponse(t *testing.T) {
	for _, wiring := range []string{"explicit_killer", "timeout_extender_fallback"} {
		t.Run(wiring, func(t *testing.T) {
			var envdStarts atomic.Int32
			var deletes atomic.Int32
			envd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				envdStarts.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer envd.Close()

			connectEntered := make(chan struct{})
			releaseConnect := make(chan struct{})
			e2bAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx_force/connect":
					_, _ = io.Copy(io.Discard, r.Body)
					close(connectEntered)
					select {
					case <-r.Context().Done():
						return
					case <-releaseConnect:
					}
					conn, buf, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = fmt.Fprint(buf, "HTTP/1.1 20")
					_ = buf.Flush()
					_ = conn.Close()
				case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx_force":
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer e2bAPI.Close()

			e2bCfg := config.E2BConfig{
				APIKey:         "e2b_0000000000000000000000000000000000000000",
				APIURL:         e2bAPI.URL,
				SandboxURL:     e2bAPI.URL,
				RequestTimeout: 2 * time.Second,
				SandboxTimeout: 20 * time.Second,
			}
			sharedProvider := e2bruntime.NewProvider(e2bCfg)

			sqlDB := sql.OpenDB(forceStopStubConnector{now: time.Now().UTC()})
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
			if wiring == "explicit_killer" {
				deps.SandboxKiller = sharedProvider
			}
			server := NewServer(deps)

			connectDone := make(chan error, 1)
			go func() {
				connectDone <- sharedProvider.StartBackgroundCommand(t.Context(), "sbx_force", "echo hi", nil)
			}()
			<-connectEntered

			req := httptest.NewRequest(http.MethodPost, "/v1/environments/env_force/work/work_force/stop", strings.NewReader(`{"force":true}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "sk-ant-force-stop-test")
			rec := httptest.NewRecorder()
			stopDone := make(chan struct{})
			go func() {
				defer close(stopDone)
				server.ServeHTTP(rec, req)
			}()
			if cmdErr := <-connectDone; cmdErr == nil {
				close(releaseConnect)
				t.Fatal("in-flight StartBackgroundCommand() succeeded after HTTP force-stop")
			}
			close(releaseConnect)
			<-stopDone

			if rec.Code == http.StatusOK || deletes.Load() != 0 {
				t.Fatalf("partial connect response allowed force-stop: status=%d deletes=%d body=%s", rec.Code, deletes.Load(), rec.Body.String())
			}
			if envdStarts.Load() != 0 {
				t.Fatalf("envd Start calls after force-stop = %d, want 0", envdStarts.Load())
			}
		})
	}
}
