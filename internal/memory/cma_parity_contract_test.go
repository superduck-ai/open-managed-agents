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

func TestMemoryMetadataUnicodeCodePointContract(t *testing.T) {
	cjk22 := "一二三四五六七八九十一二三四五六七八九十一二"
	for _, tc := range []struct {
		name  string
		key   string
		value string
		valid bool
	}{
		{name: "22 cjk key (66 utf8 bytes)", key: cjk22, value: "x", valid: true},
		{name: "64 cjk key", key: strings.Repeat("中", 64), value: "x", valid: true},
		{name: "65 cjk key", key: strings.Repeat("中", 65), value: "x", valid: false},
		{name: "64 emoji key", key: strings.Repeat("😀", 64), value: "x", valid: true},
		{name: "65 emoji key", key: strings.Repeat("😀", 65), value: "x", valid: false},
		{name: "512 cjk value", key: "k", value: strings.Repeat("中", 512), valid: true},
		{name: "513 cjk value", key: "k", value: strings.Repeat("中", 513), valid: false},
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

type memoryNotFoundStubConn struct {
	now          time.Time
	returnStore  bool
	updatedStore bool
}

func (c *memoryNotFoundStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *memoryNotFoundStubConn) Driver() driver.Driver                        { return c }
func (*memoryNotFoundStubConn) Open(string) (driver.Conn, error) {
	return nil, errors.New("use OpenDB")
}
func (*memoryNotFoundStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (*memoryNotFoundStubConn) Close() error              { return nil }
func (*memoryNotFoundStubConn) Begin() (driver.Tx, error) { return memoryStubTx{}, nil }
func (*memoryNotFoundStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return memoryStubTx{}, nil
}

type memoryStubTx struct{}

func (memoryStubTx) Commit() error   { return nil }
func (memoryStubTx) Rollback() error { return nil }

var stubMemoryStoreCols = []string{
	"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid",
	"name", "description", "metadata", "created_at", "updated_at", "archived_at", "deleted_at",
}

func (c *memoryNotFoundStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	const (
		orgID   = "00000000-0000-0000-0000-000000000001"
		wsID    = "00000000-0000-0000-0000-000000000002"
		storeID = "00000000-0000-0000-0000-000000000003"
	)
	if strings.Contains(query, "UPDATE memory_stores") {
		c.updatedStore = true
		name, _ := args[0].Value.(string)
		desc, _ := args[1].Value.(string)
		return &memoryStubRows{
			columns: stubMemoryStoreCols,
			rows: [][]driver.Value{{
				storeID, "memstr_1", orgID, wsID, nil,
				name, desc, []byte(`{}`), c.now, c.now, nil, nil,
			}},
		}, nil
	}
	if strings.Contains(query, "FROM memory_stores") {
		if !c.returnStore {
			return &memoryStubRows{columns: stubMemoryStoreCols, rows: nil}, nil
		}
		return &memoryStubRows{
			columns: stubMemoryStoreCols,
			rows: [][]driver.Value{{
				storeID, "memstr_1", orgID, wsID, nil,
				"existing-store", "old-desc", []byte(`{}`), c.now, c.now, nil, nil,
			}},
		}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

type memoryStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *memoryStubRows) Columns() []string { return r.columns }
func (r *memoryStubRows) Close() error      { return nil }
func (r *memoryStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestMemoryNullableInputContract(t *testing.T) {
	now := time.Date(2026, time.December, 31, 0, 0, 0, 0, time.UTC)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}

	notFoundHandler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(&memoryNotFoundStubConn{now: now}), nil), nil, nil)

	for _, tc := range []struct {
		name       string
		path       string
		body       string
		wantStatus int
	}{
		{name: "create absent content rejected", path: "/memstr_1/memories", body: `{"path":"/a"}`, wantStatus: http.StatusBadRequest},
		{name: "create null path rejected", path: "/memstr_1/memories", body: `{"path":null,"content":"x"}`, wantStatus: http.StatusBadRequest},
		{name: "create null content accepted past validation", path: "/memstr_1/memories", body: `{"path":"/a","content":null}`, wantStatus: http.StatusNotFound},
		{name: "create empty content accepted past validation", path: "/memstr_1/memories", body: `{"path":"/a","content":""}`, wantStatus: http.StatusNotFound},
		{name: "create over 102400 byte cjk content rejected", path: "/memstr_1/memories", body: `{"path":"/a","content":"` + strings.Repeat("中", 34134) + `"}`, wantStatus: http.StatusBadRequest},
		{name: "update rename with null content accepted past validation", path: "/memstr_1/memories/mem_1", body: `{"path":"/b","content":null}`, wantStatus: http.StatusNotFound},
		{name: "update content with null path accepted past validation", path: "/memstr_1/memories/mem_1", body: `{"content":"x","path":null}`, wantStatus: http.StatusNotFound},
		{name: "update empty path rejected", path: "/memstr_1/memories/mem_1", body: `{"path":""}`, wantStatus: http.StatusBadRequest},
		{name: "update non-string content rejected", path: "/memstr_1/memories/mem_1", body: `{"content":123}`, wantStatus: http.StatusBadRequest},
		{name: "update non-string path rejected", path: "/memstr_1/memories/mem_1", body: `{"path":123}`, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
			rec := httptest.NewRecorder()
			notFoundHandler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s: status = %d body = %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}

	t.Run("update memory store with null name preserves existing name", func(t *testing.T) {
		conn := &memoryNotFoundStubConn{now: now, returnStore: true}
		handler := NewHandler(config.Config{}, db.NewWithSQLDB(sql.OpenDB(conn), nil), nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/memstr_1", strings.NewReader(`{"name":null,"description":"updated"}`))
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"existing-store"`) || !strings.Contains(rec.Body.String(), `"description":"updated"`) {
			t.Fatalf("update store status = %d body = %s, want 200 preserving existing-store", rec.Code, rec.Body.String())
		}
	})

	t.Run("boundary preserves absent vs null vs empty string", func(t *testing.T) {
		if _, state, err := parseOptionalContent(nil, "content"); err != nil || state != fieldAbsent {
			t.Fatalf("absent content = (%v, %v), want fieldAbsent", state, err)
		}
		if _, state, err := parseOptionalContent(json.RawMessage(`null`), "content"); err != nil || state != fieldNull {
			t.Fatalf("null content = (%v, %v), want fieldNull", state, err)
		}
		if val, state, err := parseOptionalContent(json.RawMessage(`""`), "content"); err != nil || state != fieldValue || val != "" {
			t.Fatalf("empty content = (%q, %v, %v), want fieldValue empty", val, state, err)
		}
		if _, state, err := parseOptionalMemoryPath(nil, "path"); err != nil || state != fieldAbsent {
			t.Fatalf("absent path = (%v, %v), want fieldAbsent", state, err)
		}
		if _, state, err := parseOptionalMemoryPath(json.RawMessage(`null`), "path"); err != nil || state != fieldNull {
			t.Fatalf("null path = (%v, %v), want fieldNull", state, err)
		}
		if val, state, err := parseOptionalMemoryPath(json.RawMessage(`"/b"`), "path"); err != nil || state != fieldValue || val != "/b" {
			t.Fatalf("value path = (%q, %v, %v), want fieldValue /b", val, state, err)
		}
	})
}
