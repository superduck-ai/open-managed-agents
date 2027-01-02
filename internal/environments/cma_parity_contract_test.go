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
	"strconv"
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
	heartbeatUpdated  bool
}

func (c *parityEnvStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *parityEnvStubConn) Driver() driver.Driver                        { return c }
func (*parityEnvStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (*parityEnvStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (*parityEnvStubConn) Close() error              { return nil }
func (*parityEnvStubConn) Begin() (driver.Tx, error) { return multiAttemptStubTx{}, nil }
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
	switch {
	case strings.Contains(query, "SELECT uuid") && strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{envID}}}, nil
	case strings.Contains(query, "SELECT COUNT(*)") && strings.Contains(query, "FROM environment_work"):
		return &multiAttemptStubRows{columns: []string{"count"}, rows: [][]driver.Value{{int64(0)}}}, nil
	case strings.Contains(query, "FROM environments") && strings.Contains(query, "LIMIT"):
		return &multiAttemptStubRows{columns: stubEnvCols, rows: nil}, nil
	case strings.Contains(query, "FROM environments"):
		return &multiAttemptStubRows{columns: stubEnvCols, rows: [][]driver.Value{{
			envID, "env_parity", orgID, wrkID, keyID, "parity-env", "", []byte(`{"type":"cloud"}`), []byte(`{}`), nil, "e2b",
			"base", nil, []byte(`{}`), nil, c.now, c.now, nil, nil,
		}}}, nil
	case strings.Contains(query, "FROM environment_work") && strings.Contains(query, "LIMIT"):
		return &multiAttemptStubRows{columns: stubWorkCols, rows: nil}, nil
	case strings.Contains(query, "UPDATE environment_work"):
		c.heartbeatUpdated = true
		return &multiAttemptStubRows{columns: stubWorkCols, rows: [][]driver.Value{{
			wrkRowID, "work_parity", orgID, wrkID, envID, "env_parity", sesID, "sesn_parity",
			[]byte(`{}`), nil, c.workState, nil, nil, c.now, c.now, c.now, int64(60),
			c.now, nil, c.now, c.now, nil, c.now, nil,
		}}}, nil
	case strings.Contains(query, "FROM environment_work"):
		var latest driver.Value
		if c.latestHeartbeatAt != nil {
			latest = *c.latestHeartbeatAt
		}
		return &multiAttemptStubRows{columns: stubWorkCols, rows: [][]driver.Value{{
			wrkRowID, "work_parity", orgID, wrkID, envID, "env_parity", sesID, "sesn_parity",
			[]byte(`{}`), nil, c.workState, nil, nil, c.now, c.now, latest, int64(60),
			c.now, nil, c.now, c.now, nil, c.now, nil,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

func TestEnvironmentDeleteReceiptIncludesNamedID(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	conn := &parityEnvStubConn{now: now, workState: "active"}
	handler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(conn), nil), nil)

	req := httptest.NewRequest(http.MethodDelete, "/env_parity?beta=true", nil)
	req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE environment status = %d body = %s", rec.Code, rec.Body.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal delete receipt: %v", err)
	}
	if decoded["type"] != "environment_deleted" || decoded["id"] != "env_parity" || decoded["environment_id"] != "env_parity" {
		t.Fatalf("delete receipt = %s, want id and environment_id equal to env_parity", rec.Body.String())
	}
}

func TestEnvironmentAndWorkPaginationLimitUpperBound1000(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	conn := &parityEnvStubConn{now: now, workState: "active"}
	handler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(conn), nil), nil)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}

	if got, err := parseLimit(httptest.NewRequest(http.MethodGet, "/", nil)); err != nil || got != 20 {
		t.Fatalf("default parseLimit = (%d, %v), want (20, nil)", got, err)
	}

	for _, path := range []string{"/", "/env_parity/work"} {
		for _, limit := range []int{1, 100, 101, 1000} {
			t.Run(path+"_ok_"+strconv.Itoa(limit), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, path+"?limit="+strconv.Itoa(limit), nil)
				req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s?limit=%d status = %d body = %s, want 200", path, limit, rec.Code, rec.Body.String())
				}
			})
		}
		for _, limit := range []int{0, 1001} {
			t.Run(path+"_bad_"+strconv.Itoa(limit), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, path+"?limit="+strconv.Itoa(limit), nil)
				req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "limit must be between 1 and 1000") {
					t.Fatalf("GET %s?limit=%d status = %d body = %s, want 400 with 1..1000 message", path, limit, rec.Code, rec.Body.String())
				}
			})
		}
	}
}

func TestEnvironmentWorkHeartbeatStopStateSkipsPrecondition(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	prev := now.Add(-10 * time.Second)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}

	for _, state := range []string{"stopping", "stopped"} {
		t.Run(state+"_with_stale_expected_last_heartbeat_succeeds", func(t *testing.T) {
			conn := &parityEnvStubConn{now: now, workState: state, latestHeartbeatAt: &prev}
			handler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(conn), nil), nil)
			req := httptest.NewRequest(http.MethodPost, "/env_parity/work/work_parity/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil)
			req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("heartbeat state=%s status = %d body = %s, want 200", state, rec.Code, rec.Body.String())
			}
			var decoded heartbeatResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
				t.Fatalf("unmarshal heartbeat: %v", err)
			}
			if decoded.Type != "work_heartbeat" || decoded.State != state || decoded.LeaseExtended {
				t.Fatalf("heartbeat response = %+v, want type=work_heartbeat state=%s lease_extended=false", decoded, state)
			}
		})
	}

	t.Run("active_with_stale_expected_last_heartbeat_returns_412", func(t *testing.T) {
		conn := &parityEnvStubConn{now: now, workState: "active", latestHeartbeatAt: &prev}
		handler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(conn), nil), nil)
		req := httptest.NewRequest(http.MethodPost, "/env_parity/work/work_parity/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("active stale heartbeat status = %d body = %s, want 412", rec.Code, rec.Body.String())
		}
	})
}

func TestEnvironmentMetadataUnicodeCodePointContract(t *testing.T) {
	cjk22 := "一二三四五六七八九十一二三四五六七八九十一二"
	for _, tc := range []struct {
		name  string
		key   string
		value string
		valid bool
	}{
		{name: "22 cjk key", key: cjk22, value: "x", valid: true},
		{name: "64 cjk key", key: strings.Repeat("中", 64), value: "x", valid: true},
		{name: "65 cjk key", key: strings.Repeat("中", 65), value: "x", valid: false},
		{name: "512 emoji value", key: "k", value: strings.Repeat("😀", 512), valid: true},
		{name: "513 emoji value", key: "k", value: strings.Repeat("😀", 513), valid: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMetadata(map[string]string{tc.key: tc.value})
			if (err == nil) != tc.valid {
				t.Fatalf("validateMetadata(%s) err = %v, want valid=%v", tc.name, err, tc.valid)
			}
		})
	}
}

func TestEnvironmentUpdateNullableNameContract(t *testing.T) {
	handler := NewHandler(config.Config{}, nil, nil)
	current := db.Environment{
		ExternalID:  "env_nullable",
		Name:        "existing-name",
		Description: "old",
		Config:      json.RawMessage(`{"type":"cloud"}`),
		Metadata:    json.RawMessage(`{}`),
	}

	next, err := handler.applyEnvironmentMutation(current, environmentMutationRequest{
		Name:        json.RawMessage(`null`),
		Description: json.RawMessage(`"d"`),
	})
	if err != nil {
		t.Fatalf("applyEnvironmentMutation(name=null) err = %v, want nil", err)
	}
	if next.Name != "existing-name" || next.Description != "d" {
		t.Fatalf("applyEnvironmentMutation(name=null) = (name=%q, desc=%q), want (existing-name, d)", next.Name, next.Description)
	}

	if _, err := handler.applyEnvironmentMutation(current, environmentMutationRequest{
		Name: json.RawMessage(`""`),
	}); err == nil {
		t.Fatal("applyEnvironmentMutation(name=\"\") accepted empty string")
	}

	createReq := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":null}`))
	createReq = createReq.WithContext(auth.WithPrincipal(createReq.Context(), auth.Principal{CredentialType: auth.CredentialTypeAPIKey}))
	createRec := httptest.NewRecorder()
	handler.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusBadRequest {
		t.Fatalf("create with name=null status = %d, want 400", createRec.Code)
	}
}
