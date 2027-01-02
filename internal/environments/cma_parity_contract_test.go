package environments

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type parityEnvStubConn struct {
	now               time.Time
	workState         string
	latestHeartbeatAt *time.Time
	workUpdates       int
}

func (c *parityEnvStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *parityEnvStubConn) Driver() driver.Driver                        { return c }
func (*parityEnvStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (*parityEnvStubConn) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("unsupported") }
func (*parityEnvStubConn) Close() error                                   { return nil }
func (*parityEnvStubConn) Begin() (driver.Tx, error)                      { return multiAttemptStubTx{}, nil }
func (*parityEnvStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return multiAttemptStubTx{}, nil
}
func (*parityEnvStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

func (c *parityEnvStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID, wrkID, keyID    = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
		envID, wrkRowID, sesID = "00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005", "00000000-0000-0000-0000-000000000006"
	)
	workRow := func(latest driver.Value) driver.Rows {
		return &multiAttemptStubRows{columns: stubWorkCols, rows: [][]driver.Value{{
			wrkRowID, "work_parity", orgID, wrkID, envID, "env_parity", sesID, "sesn_parity",
			[]byte(`{}`), nil, c.workState, nil, nil, c.now, c.now, latest, int64(60),
			c.now, nil, c.now, c.now, nil, c.now, nil,
		}}}
	}
	switch {
	case strings.Contains(query, "SELECT uuid") && strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{envID}}}, nil
	case strings.Contains(query, "SELECT COUNT(*)") && strings.Contains(query, "FROM environment_work"):
		return &multiAttemptStubRows{columns: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(query, "FROM environments") && strings.Contains(query, "LIMIT"):
		return &multiAttemptStubRows{columns: stubEnvCols}, nil
	case strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{columns: stubEnvCols, rows: [][]driver.Value{{
			envID, "env_parity", orgID, wrkID, keyID, "parity-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
			"base", nil, []byte(`{}`), nil, c.now, c.now, nil, nil,
		}}}, nil
	case strings.Contains(query, "FROM environment_work") && strings.Contains(query, "LIMIT"):
		return &multiAttemptStubRows{columns: stubWorkCols}, nil
	case strings.Contains(query, "UPDATE environment_work"):
		c.workUpdates++
		return workRow(c.now), nil
	case strings.Contains(query, "FROM environment_work"):
		var latest driver.Value
		if c.latestHeartbeatAt != nil {
			latest = *c.latestHeartbeatAt
		}
		return workRow(latest), nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

func newParityEnvHandler(t *testing.T, conn *parityEnvStubConn) *Handler {
	t.Helper()
	database := db.NewWithSQLDB(sql.OpenDB(conn), nil)
	t.Cleanup(database.Close)
	return NewHandler(config.Config{}, database, nil)
}

func doParityEnvRequest(h *Handler, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEnvironmentDeleteReceiptAndPaginationLimit1000(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	handler := newParityEnvHandler(t, &parityEnvStubConn{now: now, workState: "active"})

	rec := doParityEnvRequest(handler, http.MethodDelete, "/env_parity?beta=true", "")
	var receipt map[string]any
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &receipt) != nil ||
		receipt["type"] != "environment_deleted" || receipt["id"] != "env_parity" || receipt["environment_id"] != "env_parity" {
		t.Fatalf("DELETE environment = (%d, %s), want id and environment_id = env_parity", rec.Code, rec.Body.String())
	}

	if got, err := parseLimit(httptest.NewRequest(http.MethodGet, "/", nil)); err != nil || got != 20 {
		t.Fatalf("default parseLimit = (%d, %v), want (20, nil)", got, err)
	}
	for _, path := range []string{"/", "/env_parity/work"} {
		for _, limit := range []string{"1", "100", "101", "1000"} {
			if rec := doParityEnvRequest(handler, http.MethodGet, path+"?limit="+limit, ""); rec.Code != http.StatusOK {
				t.Fatalf("GET %s?limit=%s = (%d, %s), want 200", path, limit, rec.Code, rec.Body.String())
			}
		}
		for _, limit := range []string{"-1", "0", "abc", "1001"} {
			rec := doParityEnvRequest(handler, http.MethodGet, path+"?limit="+limit, "")
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "limit must be between 1 and 1000") {
				t.Fatalf("GET %s?limit=%s = (%d, %s), want 400", path, limit, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestEnvironmentWorkHeartbeatStopStateSkipsPrecondition(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	prev := now.Add(-10 * time.Second)
	for _, state := range []string{"stopping", "stopped"} {
		for _, expected := range []string{"NO_HEARTBEAT", prev.Format(time.RFC3339)} {
			conn := &parityEnvStubConn{now: now, workState: state, latestHeartbeatAt: &prev}
			handler := newParityEnvHandler(t, conn)
			rec := doParityEnvRequest(handler, http.MethodPost, "/env_parity/work/work_parity/heartbeat?desired_ttl_seconds=120&expected_last_heartbeat="+expected, "")
			var decoded heartbeatResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &decoded) != nil ||
				decoded.Type != "work_heartbeat" || decoded.State != state || decoded.LeaseExtended ||
				decoded.LastHeartbeat != prev.Format(time.RFC3339) || decoded.TTLSeconds != 60 || conn.workUpdates != 0 {
				t.Fatalf("heartbeat state=%s expected=%s = (%d, %s, updates=%d), want 200 lease_extended=false 0 updates", state, expected, rec.Code, rec.Body.String(), conn.workUpdates)
			}
		}
	}
	conn := &parityEnvStubConn{now: now, workState: "active", latestHeartbeatAt: &prev}
	handler := newParityEnvHandler(t, conn)
	if rec := doParityEnvRequest(handler, http.MethodPost, "/env_parity/work/work_parity/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", ""); rec.Code != http.StatusPreconditionFailed || conn.workUpdates != 0 {
		t.Fatalf("active stale heartbeat = (%d, %s, updates=%d), want 412 0 updates", rec.Code, rec.Body.String(), conn.workUpdates)
	}
}

func TestEnvironmentMetadataAndNullableNameContract(t *testing.T) {
	if err := validateMetadata(map[string]string{strings.Repeat("中", 64): strings.Repeat("😀", 512)}); err != nil {
		t.Fatalf("validateMetadata(64 cjk, 512 emoji) err = %v", err)
	}
	if err := validateMetadata(map[string]string{strings.Repeat("中", 65): "x"}); err == nil {
		t.Fatal("validateMetadata(65 cjk) accepted >64 runes")
	}

	handler := NewHandler(config.Config{}, nil, nil)
	current := db.Environment{
		ExternalID: "env_nullable", Name: "existing-name", Description: "old",
		Config: json.RawMessage(`{"type":"cloud"}`), Metadata: json.RawMessage(`{}`),
	}
	next, err := handler.applyEnvironmentMutation(current, environmentMutationRequest{
		Name: json.RawMessage(`null`), Description: json.RawMessage(`"d"`),
	})
	if err != nil || next.Name != "existing-name" || next.Description != "d" {
		t.Fatalf("applyEnvironmentMutation(name=null) = (%q, %q, %v), want (existing-name, d, nil)", next.Name, next.Description, err)
	}
	for _, bad := range []string{`""`, `"   "`} {
		if _, err := handler.applyEnvironmentMutation(current, environmentMutationRequest{Name: json.RawMessage(bad)}); err == nil {
			t.Fatalf("applyEnvironmentMutation(name=%s) err = nil, want error", bad)
		}
	}
	if rec := doParityEnvRequest(handler, http.MethodPost, "/", `{"name":null}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("create with name=null status = %d, want 400", rec.Code)
	}
}
