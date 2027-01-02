package memory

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

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type memoryParityStubConn struct {
	now         time.Time
	returnStore bool
}

func (c *memoryParityStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *memoryParityStubConn) Driver() driver.Driver                        { return c }
func (*memoryParityStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (*memoryParityStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (*memoryParityStubConn) Close() error              { return nil }
func (*memoryParityStubConn) Begin() (driver.Tx, error) { return memoryParityStubTx{}, nil }
func (*memoryParityStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return memoryParityStubTx{}, nil
}

type memoryParityStubTx struct{}

func (memoryParityStubTx) Commit() error   { return nil }
func (memoryParityStubTx) Rollback() error { return nil }

var stubMemoryStoreCols = strings.Split("uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,name,description,metadata,created_at,updated_at,archived_at,deleted_at", ",")

func (c *memoryParityStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID, wsID, storeID = "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"
	)
	switch {
	case strings.Contains(query, "UPDATE memory_stores"):
		name, _ := args[0].Value.(string)
		desc, _ := args[1].Value.(string)
		return &memoryParityStubRows{columns: stubMemoryStoreCols, rows: [][]driver.Value{{
			storeID, "memstr_1", orgID, wsID, nil, name, desc, []byte(`{}`), c.now, c.now, nil, nil,
		}}}, nil
	case strings.Contains(query, "FROM memory_stores"):
		if !c.returnStore {
			return &memoryParityStubRows{columns: stubMemoryStoreCols}, nil
		}
		return &memoryParityStubRows{columns: stubMemoryStoreCols, rows: [][]driver.Value{{
			storeID, "memstr_1", orgID, wsID, nil, "existing-store", "old-desc", []byte(`{}`), c.now, c.now, nil, nil,
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type memoryParityStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *memoryParityStubRows) Columns() []string { return r.columns }
func (r *memoryParityStubRows) Close() error      { return nil }
func (r *memoryParityStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestMemoryMetadataAndNullableInputContract(t *testing.T) {
	if err := validateMetadata(map[string]string{strings.Repeat("中", 64): strings.Repeat("😀", 512)}); err != nil {
		t.Fatalf("validateMetadata(64 cjk, 512 emoji) err = %v", err)
	}
	if err := validateMetadata(map[string]string{strings.Repeat("中", 65): "x"}); err == nil {
		t.Fatal("validateMetadata(65 cjk) accepted >64 runes")
	}

	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}
	newHandler := func(returnStore bool) *Handler {
		database := db.NewWithSQLDB(sql.OpenDB(&memoryParityStubConn{now: now, returnStore: returnStore}), nil)
		t.Cleanup(database.Close)
		return NewHandler(config.Config{}, database, nil, nil)
	}
	doPost := func(h *Handler, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	notFoundHandler := newHandler(false)
	for _, tc := range []struct {
		name       string
		path       string
		body       string
		wantStatus int
	}{
		{name: "store create null name rejected", path: "/", body: `{"name":null}`, wantStatus: http.StatusBadRequest},
		{name: "create absent content rejected", path: "/memstr_1/memories", body: `{"path":"/a"}`, wantStatus: http.StatusBadRequest},
		{name: "create null path rejected", path: "/memstr_1/memories", body: `{"path":null,"content":"x"}`, wantStatus: http.StatusBadRequest},
		{name: "create null content accepted", path: "/memstr_1/memories", body: `{"path":"/a","content":null}`, wantStatus: http.StatusNotFound},
		{name: "create empty content accepted", path: "/memstr_1/memories", body: `{"path":"/a","content":""}`, wantStatus: http.StatusNotFound},
		{name: "create over 102400 byte cjk rejected", path: "/memstr_1/memories", body: `{"path":"/a","content":"` + strings.Repeat("中", 34134) + `"}`, wantStatus: http.StatusBadRequest},
		{name: "update rename with null content accepted", path: "/memstr_1/memories/mem_1", body: `{"path":"/b","content":null}`, wantStatus: http.StatusNotFound},
		{name: "update content with null path accepted", path: "/memstr_1/memories/mem_1", body: `{"content":"x","path":null}`, wantStatus: http.StatusNotFound},
		{name: "update only null content accepted", path: "/memstr_1/memories/mem_1", body: `{"content":null}`, wantStatus: http.StatusNotFound},
		{name: "update only null path accepted", path: "/memstr_1/memories/mem_1", body: `{"path":null}`, wantStatus: http.StatusNotFound},
		{name: "update empty object accepted", path: "/memstr_1/memories/mem_1", body: `{}`, wantStatus: http.StatusNotFound},
		{name: "update empty path rejected", path: "/memstr_1/memories/mem_1", body: `{"path":""}`, wantStatus: http.StatusBadRequest},
		{name: "update non-string content rejected", path: "/memstr_1/memories/mem_1", body: `{"content":123}`, wantStatus: http.StatusBadRequest},
		{name: "update non-string path rejected", path: "/memstr_1/memories/mem_1", body: `{"path":123}`, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rec := doPost(notFoundHandler, tc.path, tc.body); rec.Code != tc.wantStatus {
				t.Fatalf("%s: status = %d body = %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}

	rec := doPost(newHandler(true), "/memstr_1", `{"name":null,"description":"updated"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"existing-store"`) || !strings.Contains(rec.Body.String(), `"description":"updated"`) {
		t.Fatalf("update store = (%d, %s), want 200 preserving existing-store", rec.Code, rec.Body.String())
	}

	if _, state, err := parseOptionalContent(nil, "content"); err != nil || state != fieldAbsent {
		t.Fatalf("absent content = (%v, %v)", state, err)
	}
	if _, state, err := parseOptionalContent(json.RawMessage(`null`), "content"); err != nil || state != fieldNull {
		t.Fatalf("null content = (%v, %v)", state, err)
	}
	if val, state, err := parseOptionalContent(json.RawMessage(`""`), "content"); err != nil || state != fieldValue || val != "" {
		t.Fatalf("empty content = (%q, %v, %v)", val, state, err)
	}
	if _, state, err := parseOptionalMemoryPath(nil, "path"); err != nil || state != fieldAbsent {
		t.Fatalf("absent path = (%v, %v)", state, err)
	}
	if _, state, err := parseOptionalMemoryPath(json.RawMessage(`null`), "path"); err != nil || state != fieldNull {
		t.Fatalf("null path = (%v, %v)", state, err)
	}
	if val, state, err := parseOptionalMemoryPath(json.RawMessage(`"/b"`), "path"); err != nil || state != fieldValue || val != "/b" {
		t.Fatalf("value path = (%q, %v, %v)", val, state, err)
	}
}
