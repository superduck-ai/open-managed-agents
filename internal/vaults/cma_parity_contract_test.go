package vaults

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

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type vaultDeleteStubConn struct{}

func (c vaultDeleteStubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c vaultDeleteStubConn) Driver() driver.Driver                        { return c }
func (vaultDeleteStubConn) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (vaultDeleteStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (vaultDeleteStubConn) Close() error              { return nil }
func (vaultDeleteStubConn) Begin() (driver.Tx, error) { return vaultDeleteStubTx{}, nil }
func (vaultDeleteStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return vaultDeleteStubTx{}, nil
}

type vaultDeleteStubTx struct{}

func (vaultDeleteStubTx) Commit() error   { return nil }
func (vaultDeleteStubTx) Rollback() error { return nil }

func (vaultDeleteStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

func (vaultDeleteStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM vaults"):
		return &vaultDeleteStubRows{
			columns: []string{"uuid"},
			rows:    [][]driver.Value{{"00000000-0000-0000-0000-000000000010"}},
		}, nil
	case strings.Contains(query, "DELETE FROM vault_credentials"):
		return &vaultDeleteStubRows{
			columns: []string{"external_id"},
			rows:    nil,
		}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
}

type vaultDeleteStubRows struct {
	columns []string
	rows    [][]driver.Value
	index   int
}

func (r *vaultDeleteStubRows) Columns() []string { return r.columns }
func (r *vaultDeleteStubRows) Close() error      { return nil }
func (r *vaultDeleteStubRows) Next(dest []driver.Value) error {
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestVaultDeleteReceiptIncludesNamedIDOnlyOnVaultDelete(t *testing.T) {
	database := db.NewWithSQLDB(sql.OpenDB(vaultDeleteStubConn{}), nil)
	handler := NewHandler(config.Config{}, database, nil, nil, nil)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}

	vaultReq := httptest.NewRequest(http.MethodDelete, "/vlt_1?beta=true", nil)
	vaultReq = vaultReq.WithContext(auth.WithPrincipal(vaultReq.Context(), principal))
	vaultRec := httptest.NewRecorder()
	handler.ServeHTTP(vaultRec, vaultReq)
	if vaultRec.Code != http.StatusOK {
		t.Fatalf("DELETE vault status = %d body = %s", vaultRec.Code, vaultRec.Body.String())
	}
	var vaultResp map[string]any
	if err := json.Unmarshal(vaultRec.Body.Bytes(), &vaultResp); err != nil {
		t.Fatalf("unmarshal vault delete: %v", err)
	}
	if vaultResp["type"] != "vault_deleted" || vaultResp["id"] != "vlt_1" || vaultResp["vault_id"] != "vlt_1" {
		t.Fatalf("vault delete receipt = %s, want id and vault_id equal to vlt_1", vaultRec.Body.String())
	}

	credReq := httptest.NewRequest(http.MethodDelete, "/vlt_1/credentials/vcrd_1?beta=true", nil)
	credReq = credReq.WithContext(auth.WithPrincipal(credReq.Context(), principal))
	credRec := httptest.NewRecorder()
	handler.ServeHTTP(credRec, credReq)
	if credRec.Code != http.StatusOK {
		t.Fatalf("DELETE credential status = %d body = %s", credRec.Code, credRec.Body.String())
	}
	var credResp map[string]any
	if err := json.Unmarshal(credRec.Body.Bytes(), &credResp); err != nil {
		t.Fatalf("unmarshal credential delete: %v", err)
	}
	if credResp["type"] != "vault_credential_deleted" || credResp["id"] != "vcrd_1" {
		t.Fatalf("credential delete receipt = %s", credRec.Body.String())
	}
	if _, exists := credResp["vault_id"]; exists {
		t.Fatalf("vault_credential_deleted unexpectedly contains vault_id: %s", credRec.Body.String())
	}
}

func TestVaultMetadataAndDisplayNameUnicodeCodePointContract(t *testing.T) {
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

	if err := validateDisplayName(strings.Repeat("中", 255)); err != nil {
		t.Fatalf("validateDisplayName(255 cjk) err = %v, want nil", err)
	}
	if err := validateDisplayName(strings.Repeat("中", 256)); err == nil {
		t.Fatal("validateDisplayName(256 cjk) accepted >255 runes")
	}
}
