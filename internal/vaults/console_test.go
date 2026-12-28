package vaults

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeConsoleVaultLister struct {
	gotParams db.ListVaultsPageParams
	vaults    []db.Vault
	hasMore   bool
	err       error
}

func (f *fakeConsoleVaultLister) ListVaultsPage(_ context.Context, params db.ListVaultsPageParams) ([]db.Vault, bool, error) {
	f.gotParams = params
	if f.err != nil {
		return nil, false, f.err
	}
	return f.vaults, f.hasMore, nil
}

func consoleVaultRequest(target string, principal *auth.Principal) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if principal != nil {
		req = req.WithContext(auth.WithPrincipal(req.Context(), *principal))
	}
	return req
}

func TestConsoleListVaultsRejectsInvalidRequests(t *testing.T) {
	h := &Handler{}
	validPrincipal := auth.Principal{
		CredentialType: auth.CredentialTypePlatformSession,
		WorkspaceUUID:  "11111111-1111-4111-8111-111111111111",
	}

	tests := []struct {
		name       string
		target     string
		principal  *auth.Principal
		storeErr   error
		wantStatus int
	}{
		{name: "unauthenticated", target: "/vaults", wantStatus: http.StatusUnauthorized},
		{
			name:   "api key rejected",
			target: "/vaults",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypeAPIKey,
				WorkspaceUUID:  validPrincipal.WorkspaceUUID,
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "missing workspace rejected",
			target: "/vaults",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypePlatformSession,
			},
			wantStatus: http.StatusForbidden,
		},
		{name: "limit zero", target: "/vaults?limit=0", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "limit above max", target: "/vaults?limit=101", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "invalid cursor", target: "/vaults?page=not-valid-base64", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "invalid include_archived", target: "/vaults?include_archived=maybe", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long ascii", target: "/vaults?search=" + strings.Repeat("a", 257), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long chinese runes", target: "/vaults?search=" + url.QueryEscape(strings.Repeat("凭", 257)), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "store failure", target: "/vaults?search=prod", principal: &validPrincipal, storeErr: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeConsoleVaultLister{err: tt.storeErr}
			recorder := httptest.NewRecorder()
			h.consoleList(store).ServeHTTP(recorder, consoleVaultRequest(tt.target, tt.principal))
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
		})
	}
}

func TestConsoleListVaultsSearchPaginationAndRunes(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	vault := db.Vault{
		UUID:          "22222222-2222-4222-8222-222222222222",
		ExternalID:    "vlt_01abc00000000000000001",
		WorkspaceUUID: "11111111-1111-4111-8111-111111111111",
		DisplayName:   "Prod_100% Vault",
		Metadata:      json.RawMessage(`{"env":"prod"}`),
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
	}
	principal := auth.Principal{
		CredentialType: auth.CredentialTypePlatformSession,
		WorkspaceUUID:  vault.WorkspaceUUID,
	}
	h := &Handler{}

	store := &fakeConsoleVaultLister{vaults: []db.Vault{vault}, hasMore: true}
	recorder := httptest.NewRecorder()
	h.consoleList(store).ServeHTTP(recorder, consoleVaultRequest("/vaults?search=%20100%25_%5C%20&limit=10&include_archived=true", &principal))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.gotParams.WorkspaceUUID != vault.WorkspaceUUID || store.gotParams.Search != `100%_\` || store.gotParams.Limit != 10 || !store.gotParams.IncludeArchived {
		t.Fatalf("unexpected params: %+v", store.gotParams)
	}
	var page vaultPageResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(page.Data) != 1 || page.Data[0].ID != vault.ExternalID || page.Data[0].DisplayName != vault.DisplayName || page.NextPage == nil {
		t.Fatalf("unexpected page response: %+v", page)
	}

	nextStore := &fakeConsoleVaultLister{}
	nextRecorder := httptest.NewRecorder()
	h.consoleList(nextStore).ServeHTTP(nextRecorder, consoleVaultRequest("/vaults?search=%20%20&page="+*page.NextPage, &principal))
	if nextRecorder.Code != http.StatusOK {
		t.Fatalf("second page status = %d, want 200: %s", nextRecorder.Code, nextRecorder.Body.String())
	}
	if nextStore.gotParams.Search != "" || nextStore.gotParams.Cursor == nil || nextStore.gotParams.Cursor.UUID != vault.UUID {
		t.Fatalf("unexpected second page params: %+v", nextStore.gotParams)
	}

	runeSearch := strings.Repeat("凭", 256)
	runeStore := &fakeConsoleVaultLister{}
	runeRecorder := httptest.NewRecorder()
	h.consoleList(runeStore).ServeHTTP(runeRecorder, consoleVaultRequest("/vaults?search="+url.QueryEscape(runeSearch), &principal))
	if runeRecorder.Code != http.StatusOK {
		t.Fatalf("256-rune search status = %d, want 200: %s", runeRecorder.Code, runeRecorder.Body.String())
	}
	if runeStore.gotParams.Search != runeSearch {
		t.Fatalf("256-rune search mismatch: len=%d", len(runeStore.gotParams.Search))
	}
}

func TestPublicListVaultsRouteIgnoresSearchQueryParam(t *testing.T) {
	var capturedSQL string
	var capturedArgs []driver.NamedValue
	sqlDB := sql.OpenDB(&vaultQueryCaptureConnector{
		onQuery: func(query string, args []driver.NamedValue) {
			capturedSQL = query
			capturedArgs = append([]driver.NamedValue(nil), args...)
		},
	})
	t.Cleanup(func() { _ = sqlDB.Close() })

	handler := NewHandler(config.Config{}, db.NewFromSQLDB(sqlDB), nil, nil, nil)
	principal := auth.Principal{
		CredentialType: auth.CredentialTypeAPIKey,
		WorkspaceUUID:  "11111111-1111-4111-8111-111111111111",
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, consoleVaultRequest("/?search=ignored&limit=5", &principal))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(strings.ToUpper(capturedSQL), "ILIKE") {
		t.Fatalf("public /v1/vaults SQL unexpectedly filtered by search: %s", capturedSQL)
	}
	for _, arg := range capturedArgs {
		if value, ok := arg.Value.(string); ok && strings.Contains(value, "ignored") {
			t.Fatalf("public /v1/vaults bound search argument %q", value)
		}
	}
}

type vaultQueryCaptureConnector struct {
	onQuery func(string, []driver.NamedValue)
}

func (c *vaultQueryCaptureConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *vaultQueryCaptureConnector) Driver() driver.Driver                        { return nil }
func (c *vaultQueryCaptureConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused")
}
func (c *vaultQueryCaptureConnector) Close() error              { return nil }
func (c *vaultQueryCaptureConnector) Begin() (driver.Tx, error) { return nil, errors.New("unused") }
func (c *vaultQueryCaptureConnector) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.onQuery(query, args)
	return emptyVaultRows{}, nil
}

type emptyVaultRows struct{}

func (emptyVaultRows) Columns() []string {
	return []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid", "display_name", "metadata", "created_at", "updated_at", "archived_at", "deleted_at"}
}
func (emptyVaultRows) Close() error              { return nil }
func (emptyVaultRows) Next([]driver.Value) error { return io.EOF }
