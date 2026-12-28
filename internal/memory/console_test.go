package memory

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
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

type fakeConsoleMemoryStoreLister struct {
	gotParams db.ListMemoryStoresPageParams
	stores    []db.MemoryStore
	hasMore   bool
	err       error
}

func (f *fakeConsoleMemoryStoreLister) ListMemoryStoresPage(_ context.Context, params db.ListMemoryStoresPageParams) ([]db.MemoryStore, bool, error) {
	f.gotParams = params
	if f.err != nil {
		return nil, false, f.err
	}
	return f.stores, f.hasMore, nil
}

func consoleMemoryRequest(target string, principal *auth.Principal) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if principal != nil {
		req = req.WithContext(auth.WithPrincipal(req.Context(), *principal))
	}
	return req
}

func TestConsoleListMemoryStoresRejectsInvalidRequests(t *testing.T) {
	h := &Handler{logger: slog.Default()}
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
		{name: "unauthenticated", target: "/memory_stores", wantStatus: http.StatusUnauthorized},
		{
			name:   "api key rejected",
			target: "/memory_stores",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypeAPIKey,
				WorkspaceUUID:  validPrincipal.WorkspaceUUID,
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "missing workspace rejected",
			target: "/memory_stores",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypePlatformSession,
			},
			wantStatus: http.StatusForbidden,
		},
		{name: "limit zero", target: "/memory_stores?limit=0", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "limit above max", target: "/memory_stores?limit=101", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "invalid cursor", target: "/memory_stores?page=not-valid-base64", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "invalid include_archived", target: "/memory_stores?include_archived=nope", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long ascii", target: "/memory_stores?search=" + strings.Repeat("x", 257), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long chinese runes", target: "/memory_stores?search=" + url.QueryEscape(strings.Repeat("记", 257)), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "store failure", target: "/memory_stores?search=notes", principal: &validPrincipal, storeErr: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeConsoleMemoryStoreLister{err: tt.storeErr}
			recorder := httptest.NewRecorder()
			h.consoleListStores(store).ServeHTTP(recorder, consoleMemoryRequest(tt.target, tt.principal))
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
		})
	}
}

func TestConsoleListMemoryStoresSearchPaginationAndRunes(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	record := db.MemoryStore{
		UUID:          "33333333-3333-4333-8333-333333333333",
		ExternalID:    "memstore_01abc000000000000001",
		WorkspaceUUID: "11111111-1111-4111-8111-111111111111",
		Name:          "Team_50% Memory",
		Description:   "Shared preferences",
		Metadata:      json.RawMessage(`{}`),
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
	}
	principal := auth.Principal{
		CredentialType: auth.CredentialTypePlatformSession,
		WorkspaceUUID:  record.WorkspaceUUID,
	}
	h := &Handler{logger: slog.Default()}

	store := &fakeConsoleMemoryStoreLister{stores: []db.MemoryStore{record}, hasMore: true}
	recorder := httptest.NewRecorder()
	h.consoleListStores(store).ServeHTTP(recorder, consoleMemoryRequest("/memory_stores?search=%2050%25_shared%20&limit=15&include_archived=true", &principal))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.gotParams.WorkspaceUUID != record.WorkspaceUUID || store.gotParams.Search != "50%_shared" || store.gotParams.Limit != 15 || !store.gotParams.IncludeArchived {
		t.Fatalf("unexpected params: %+v", store.gotParams)
	}
	var page storePageResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(page.Data) != 1 || page.Data[0].ID != record.ExternalID || page.Data[0].Name != record.Name || page.NextPage == nil {
		t.Fatalf("unexpected page response: %+v", page)
	}

	nextStore := &fakeConsoleMemoryStoreLister{}
	nextRecorder := httptest.NewRecorder()
	h.consoleListStores(nextStore).ServeHTTP(nextRecorder, consoleMemoryRequest("/memory_stores?search=%20&page="+*page.NextPage, &principal))
	if nextRecorder.Code != http.StatusOK {
		t.Fatalf("second page status = %d, want 200: %s", nextRecorder.Code, nextRecorder.Body.String())
	}
	if nextStore.gotParams.Search != "" || nextStore.gotParams.Cursor == nil || nextStore.gotParams.Cursor.UUID != record.UUID {
		t.Fatalf("unexpected second page params: %+v", nextStore.gotParams)
	}

	runeSearch := strings.Repeat("记", 256)
	runeStore := &fakeConsoleMemoryStoreLister{}
	runeRecorder := httptest.NewRecorder()
	h.consoleListStores(runeStore).ServeHTTP(runeRecorder, consoleMemoryRequest("/memory_stores?search="+url.QueryEscape(runeSearch), &principal))
	if runeRecorder.Code != http.StatusOK {
		t.Fatalf("256-rune search status = %d, want 200: %s", runeRecorder.Code, runeRecorder.Body.String())
	}
	if runeStore.gotParams.Search != runeSearch {
		t.Fatalf("256-rune search mismatch: len=%d", len(runeStore.gotParams.Search))
	}
}

func TestPublicListMemoryStoresRouteIgnoresSearchQueryParam(t *testing.T) {
	var capturedSQL string
	var capturedArgs []driver.NamedValue
	sqlDB := sql.OpenDB(&memoryQueryCaptureConnector{
		onQuery: func(query string, args []driver.NamedValue) {
			capturedSQL = query
			capturedArgs = append([]driver.NamedValue(nil), args...)
		},
	})
	t.Cleanup(func() { _ = sqlDB.Close() })

	handler := NewHandler(config.Config{}, db.NewFromSQLDB(sqlDB), nil, slog.Default())
	principal := auth.Principal{
		CredentialType: auth.CredentialTypeAPIKey,
		WorkspaceUUID:  "11111111-1111-4111-8111-111111111111",
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, consoleMemoryRequest("/?search=ignored&limit=5", &principal))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(strings.ToUpper(capturedSQL), "ILIKE") {
		t.Fatalf("public /v1/memory_stores SQL unexpectedly filtered by search: %s", capturedSQL)
	}
	for _, arg := range capturedArgs {
		if value, ok := arg.Value.(string); ok && strings.Contains(value, "ignored") {
			t.Fatalf("public /v1/memory_stores bound search argument %q", value)
		}
	}
}

type memoryQueryCaptureConnector struct {
	onQuery func(string, []driver.NamedValue)
}

func (c *memoryQueryCaptureConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *memoryQueryCaptureConnector) Driver() driver.Driver                        { return nil }
func (c *memoryQueryCaptureConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unused")
}
func (c *memoryQueryCaptureConnector) Close() error              { return nil }
func (c *memoryQueryCaptureConnector) Begin() (driver.Tx, error) { return nil, errors.New("unused") }
func (c *memoryQueryCaptureConnector) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.onQuery(query, args)
	return emptyMemoryStoreRows{}, nil
}

type emptyMemoryStoreRows struct{}

func (emptyMemoryStoreRows) Columns() []string {
	return []string{"uuid", "external_id", "organization_uuid", "workspace_uuid", "created_by_api_key_uuid", "name", "description", "metadata", "created_at", "updated_at", "archived_at", "deleted_at"}
}
func (emptyMemoryStoreRows) Close() error              { return nil }
func (emptyMemoryStoreRows) Next([]driver.Value) error { return io.EOF }
