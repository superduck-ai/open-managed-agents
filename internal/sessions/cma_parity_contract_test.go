package sessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/agentsnapshot"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func assertAgentExecutionIdentity(t *testing.T, label string, raw json.RawMessage, wantPresent bool) {
	t.Helper()
	var agent map[string]any
	if err := json.Unmarshal(raw, &agent); err != nil {
		t.Fatalf("unmarshal %s: %v", label, err)
	}
	identity, ok := agent["execution_identity"].(map[string]any)
	if !wantPresent {
		if _, exists := agent["execution_identity"]; exists {
			t.Fatalf("%s unexpectedly contains execution_identity: %s", label, raw)
		}
		return
	}
	if !ok || identity["type"] != "service_account" {
		t.Fatalf("%s execution_identity = %#v, want service_account", label, agent["execution_identity"])
	}
}

func TestSessionAndThreadResponsesEmitExecutionIdentity(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	fresh, err := agentsnapshot.FromAgent(db.Agent{
		ExternalID: "agent_fresh", CurrentVersion: 1, Name: "fresh", Model: json.RawMessage(`{"id":"default/claude-sonnet-4-6"}`),
	})
	if err != nil {
		t.Fatalf("FromAgent: %v", err)
	}
	historical := json.RawMessage(`{"id":"agent_hist","type":"agent","version":1,"name":"hist","model":{"id":"default/claude-sonnet-4-6"},"tools":[],"mcp_servers":[],"skills":[],"metadata":{}}`)
	h := &Handler{}
	req := httptest.NewRequest(http.MethodGet, "/sesn_1", nil)

	for _, tc := range []struct {
		name     string
		snapshot json.RawMessage
	}{
		{name: "fresh", snapshot: fresh},
		{name: "historical", snapshot: historical},
	} {
		sessionResp, err := h.responseFromSessionWithResources(req, db.Session{
			ExternalID: "sesn_1", EnvironmentExternalID: "env_1", AgentSnapshot: tc.snapshot, Status: "idle", CreatedAt: now, UpdatedAt: now,
		}, nil, false)
		if err != nil {
			t.Fatalf("session %s: %v", tc.name, err)
		}
		assertAgentExecutionIdentity(t, "session "+tc.name, sessionResp.Agent, true)

		threadResp := responseFromThread(db.SessionThread{
			ExternalID: "sthr_1", SessionExternalID: "sesn_1", AgentSnapshot: tc.snapshot, Status: "idle", CreatedAt: now, UpdatedAt: now,
		})
		assertAgentExecutionIdentity(t, "thread "+tc.name, threadResp.Agent, true)
	}

	inlineThread := responseFromThread(db.SessionThread{
		ExternalID: "sthr_inline", SessionExternalID: "sesn_1", AgentSnapshot: json.RawMessage(`{"type":"inline","name":"worker","system":"sys"}`), Status: "idle", CreatedAt: now, UpdatedAt: now,
	})
	assertAgentExecutionIdentity(t, "inline thread", inlineThread.Agent, false)

	fields := changedSessionFields(
		db.Session{AgentSnapshot: historical},
		db.Session{AgentSnapshot: json.RawMessage(`{"id":"agent_hist","type":"agent","version":1,"name":"hist","tools":[{"type":"agent_toolset_20260401"}]}`)},
	)
	updatedAgentRaw, err := json.Marshal(fields["agent"])
	if err != nil {
		t.Fatalf("marshal updated session agent: %v", err)
	}
	assertAgentExecutionIdentity(t, "session.updated historical agent", updatedAgentRaw, true)
}

type sessionDeleteStubConn struct{ now time.Time }

func (c sessionDeleteStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c sessionDeleteStubConn) Driver() driver.Driver                        { return c }
func (sessionDeleteStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (sessionDeleteStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (sessionDeleteStubConn) Close() error              { return nil }
func (sessionDeleteStubConn) Begin() (driver.Tx, error) { return sessionDeleteStubTx{}, nil }
func (sessionDeleteStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return sessionDeleteStubTx{}, nil
}
func (sessionDeleteStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

type sessionDeleteStubTx struct{}

func (sessionDeleteStubTx) Commit() error   { return nil }
func (sessionDeleteStubTx) Rollback() error { return nil }

var (
	stubSessionCols    = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot,deployment_uuid,deployment_external_id,title,metadata,runtime_user_uuid,vault_ids,status,budget,budget_reached_at,budget_removed_at,usage,stats,activity,outcome_evaluations,created_at,updated_at,archived_at,deleted_at,has_public_resources", ",")
	stubResourceCols   = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,resource_type,secret_payload,file_external_id,file_path,file_ownership,github_repository_url,github_repository_checkout,mount_path,memory_store_uuid,memory_store_external_id,memory_access,memory_description,memory_instructions,memory_name,created_at,updated_at,deleted_at", ",")
	stubFilesystemCols = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,session_uuid,code_session_uuid,created_by_api_key_uuid,created_at,updated_at,deleted_at", ",")
)

func (c sessionDeleteStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	const (
		orgUUID, wsUUID, sesUUID  = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
		envUUID, agtUUID, rscUUID = "00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005", "00000000-0000-0000-0000-000000000006"
	)
	switch {
	case strings.Contains(query, "FROM session_resources"):
		return &sessionDeleteStubRows{columns: stubResourceCols, rows: [][]driver.Value{{
			rscUUID, "sesrsc_1", orgUUID, wsUUID, sesUUID, "sesn_1", "file", nil, "file_1", "/workspace/data.txt", "attached",
			nil, nil, "/workspace/data.txt", nil, nil, nil, nil, nil, nil, c.now, c.now, nil,
		}}}, nil
	case strings.Contains(query, "FROM filestore_filesystems"):
		return &sessionDeleteStubRows{columns: stubFilesystemCols, rows: [][]driver.Value{{
			"00000000-0000-0000-0000-000000000007", "fs_1", orgUUID, wsUUID, sesUUID, nil, nil, c.now, c.now, nil,
		}}}, nil
	case strings.Contains(query, "FROM sessions"):
		return &sessionDeleteStubRows{columns: stubSessionCols, rows: [][]driver.Value{{
			sesUUID, "sesn_1", orgUUID, wsUUID, nil, envUUID, "env_1", agtUUID, "agent_1", int64(1),
			[]byte(`{"id":"agent_1","type":"agent"}`), nil, nil, nil, []byte(`{}`), nil, []byte(`[]`), "idle",
			nil, nil, nil, []byte(`{}`), []byte(`{}`), nil, []byte(`[]`), c.now, c.now, nil, nil, true,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type sessionDeleteStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *sessionDeleteStubRows) Columns() []string { return r.columns }
func (r *sessionDeleteStubRows) Close() error      { return nil }
func (r *sessionDeleteStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestSessionDeleteResourceReceiptIncludesNamedID(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	database := db.NewWithSQLDB(sql.OpenDB(sessionDeleteStubConn{now: now}), nil)
	t.Cleanup(database.Close)
	handler := NewHandler(config.Config{}, database, &codesessions.Service{}, nil, nil, nil, nil)

	req := httptest.NewRequest(http.MethodDelete, "/sesn_1/resources/sesrsc_1?beta=true", nil)
	req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var decoded map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &decoded) != nil ||
		decoded["type"] != "session_resource_deleted" || decoded["id"] != "sesrsc_1" || decoded["session_resource_id"] != "sesrsc_1" {
		t.Fatalf("DELETE session resource = (%d, %s), want id and session_resource_id = sesrsc_1", rec.Code, rec.Body.String())
	}

	sessionDeleteRaw, err := json.Marshal(deleteResponse{ID: "sesn_1", Type: "session_deleted"})
	if err != nil || strings.Contains(string(sessionDeleteRaw), "session_resource_id") {
		t.Fatalf("session_deleted = (%s, %v), must not contain session_resource_id", sessionDeleteRaw, err)
	}
}
