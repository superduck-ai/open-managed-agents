package files

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeConsoleFileLister struct {
	gotParams db.ListConsoleFilesPageParams
	files     []db.FileRecord
	hasMore   bool
	err       error
}

func (f *fakeConsoleFileLister) ListConsoleFilesPage(_ context.Context, params db.ListConsoleFilesPageParams) ([]db.FileRecord, bool, error) {
	f.gotParams = params
	if f.err != nil {
		return nil, false, f.err
	}
	return f.files, f.hasMore, nil
}

func consoleFileRequest(target string, principal *auth.Principal) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if principal != nil {
		req = req.WithContext(auth.WithPrincipal(req.Context(), *principal))
	}
	return req
}

func TestConsoleListFilesRejectsInvalidRequests(t *testing.T) {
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
		{name: "unauthenticated", target: "/files", wantStatus: http.StatusUnauthorized},
		{
			name:   "api key rejected",
			target: "/files",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypeAPIKey,
				WorkspaceUUID:  validPrincipal.WorkspaceUUID,
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:   "missing workspace rejected",
			target: "/files",
			principal: &auth.Principal{
				CredentialType: auth.CredentialTypePlatformSession,
			},
			wantStatus: http.StatusForbidden,
		},
		{name: "limit zero", target: "/files?limit=0", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "limit above max", target: "/files?limit=101", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "invalid cursor", target: "/files?page=bad-cursor", principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long ascii", target: "/files?search=" + strings.Repeat("f", 257), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "search too long chinese runes", target: "/files?search=" + url.QueryEscape(strings.Repeat("文", 257)), principal: &validPrincipal, wantStatus: http.StatusBadRequest},
		{name: "store failure", target: "/files?search=report", principal: &validPrincipal, storeErr: errors.New("boom"), wantStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeConsoleFileLister{err: tt.storeErr}
			recorder := httptest.NewRecorder()
			h.consoleList(store).ServeHTTP(recorder, consoleFileRequest(tt.target, tt.principal))
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
		})
	}
}

func TestConsoleListFilesSearchAndPagination(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	record := db.FileRecord{
		UUID:          "44444444-4444-4444-8444-444444444444",
		ExternalID:    "file_01abc00000000000000001",
		WorkspaceUUID: "11111111-1111-4111-8111-111111111111",
		Filename:      "Q3_100%_report.csv",
		MimeType:      "text/csv",
		SizeBytes:     2048,
		Downloadable:  true,
		CreatedAt:     createdAt,
	}
	principal := auth.Principal{
		CredentialType: auth.CredentialTypePlatformSession,
		WorkspaceUUID:  record.WorkspaceUUID,
	}
	h := &Handler{logger: slog.Default()}

	store := &fakeConsoleFileLister{files: []db.FileRecord{record}, hasMore: true}
	recorder := httptest.NewRecorder()
	h.consoleList(store).ServeHTTP(recorder, consoleFileRequest("/files?search=%20100%25_report%20&limit=12", &principal))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if store.gotParams.WorkspaceUUID != record.WorkspaceUUID || store.gotParams.Search != "100%_report" || store.gotParams.Limit != 12 {
		t.Fatalf("unexpected params: %+v", store.gotParams)
	}
	var page consoleFilePageResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(page.Data) != 1 || page.Data[0].ID != record.ExternalID || page.Data[0].Filename != record.Filename || page.NextPage == nil {
		t.Fatalf("unexpected page response: %+v", page)
	}

	nextStore := &fakeConsoleFileLister{}
	nextRecorder := httptest.NewRecorder()
	h.consoleList(nextStore).ServeHTTP(nextRecorder, consoleFileRequest("/files?search=%20&page="+*page.NextPage, &principal))
	if nextRecorder.Code != http.StatusOK {
		t.Fatalf("second page status = %d, want 200: %s", nextRecorder.Code, nextRecorder.Body.String())
	}
	if nextStore.gotParams.Search != "" || nextStore.gotParams.Cursor == nil || nextStore.gotParams.Cursor.UUID != record.UUID {
		t.Fatalf("unexpected second page params: %+v", nextStore.gotParams)
	}

	runeSearch := strings.Repeat("文", 256)
	runeStore := &fakeConsoleFileLister{}
	runeRecorder := httptest.NewRecorder()
	h.consoleList(runeStore).ServeHTTP(runeRecorder, consoleFileRequest("/files?search="+url.QueryEscape(runeSearch), &principal))
	if runeRecorder.Code != http.StatusOK {
		t.Fatalf("256-rune search status = %d, want 200: %s", runeRecorder.Code, runeRecorder.Body.String())
	}
	if runeStore.gotParams.Search != runeSearch {
		t.Fatalf("256-rune search mismatch: len=%d", len(runeStore.gotParams.Search))
	}
}
