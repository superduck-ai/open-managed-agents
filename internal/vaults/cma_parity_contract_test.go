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
func (vaultDeleteStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

type vaultDeleteStubTx struct{}

func (vaultDeleteStubTx) Commit() error   { return nil }
func (vaultDeleteStubTx) Rollback() error { return nil }

func (vaultDeleteStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "FROM vaults"):
		return &vaultDeleteStubRows{columns: []string{"uuid"}, rows: [][]driver.Value{{"00000000-0000-0000-0000-000000000010"}}}, nil
	case strings.Contains(query, "DELETE FROM vault_credentials"):
		return &vaultDeleteStubRows{columns: []string{"external_id"}}, nil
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

func TestVaultDeleteReceiptAndUnicodeCodePointContract(t *testing.T) {
	database := db.NewWithSQLDB(sql.OpenDB(vaultDeleteStubConn{}), nil)
	t.Cleanup(database.Close)
	handler := NewHandler(config.Config{}, database, nil, nil, nil)
	principal := auth.Principal{
		OrganizationUUID: "00000000-0000-0000-0000-000000000001",
		WorkspaceUUID:    "00000000-0000-0000-0000-000000000002",
		CredentialType:   auth.CredentialTypeAPIKey,
	}
	doDelete := func(path string) (int, map[string]any, string) {
		req := httptest.NewRequest(http.MethodDelete, path, nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var decoded map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
		return rec.Code, decoded, rec.Body.String()
	}

	if code, body, raw := doDelete("/vlt_1?beta=true"); code != http.StatusOK || body["type"] != "vault_deleted" || body["id"] != "vlt_1" || body["vault_id"] != "vlt_1" {
		t.Fatalf("DELETE vault = (%d, %s), want id and vault_id = vlt_1", code, raw)
	}
	if code, body, raw := doDelete("/vlt_1/credentials/vcrd_1?beta=true"); code != http.StatusOK || body["type"] != "vault_credential_deleted" || body["id"] != "vcrd_1" || body["vault_id"] != nil {
		t.Fatalf("DELETE credential = (%d, %s), want vault_credential_deleted without vault_id", code, raw)
	}

	if err := validateMetadata(map[string]string{strings.Repeat("中", 64): strings.Repeat("😀", 512)}); err != nil {
		t.Fatalf("validateMetadata(64 cjk, 512 emoji) err = %v", err)
	}
	if err := validateMetadata(map[string]string{strings.Repeat("中", 65): "x"}); err == nil {
		t.Fatal("validateMetadata(65 cjk) accepted >64 runes")
	}
	for _, ch := range []string{"中", "😀"} {
		if err := validateDisplayName(strings.Repeat(ch, 255)); err != nil {
			t.Fatalf("validateDisplayName(255x%q) err = %v", ch, err)
		}
		if err := validateDisplayName(strings.Repeat(ch, 256)); err == nil {
			t.Fatalf("validateDisplayName(256x%q) accepted >255 runes", ch)
		}
	}
}
