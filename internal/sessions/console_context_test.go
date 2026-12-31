package sessions

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

func TestConsoleContextRequiresSessionAccess(t *testing.T) {
	h := &Handler{errorAdapter: httpapi.NewErrorAdapter(nil)}
	w := httptest.NewRecorder()
	h.ConsoleContext().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got status %d", w.Code)
	}
}

func TestConsoleSessionListAuthAndValidation(t *testing.T) {
	h := &Handler{errorAdapter: httpapi.NewErrorAdapter(nil)}
	routes := h.ConsoleRoutes()

	t.Run("rejects unauthenticated", func(t *testing.T) {
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("rejects non platform credential", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			CredentialType: auth.CredentialTypeAPIKey,
			WorkspaceUUID:  "ws_1",
		}))
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", w.Code)
		}
	})

	t.Run("rejects missing workspace", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			CredentialType: auth.CredentialTypePlatformSession,
		}))
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", w.Code)
		}
	})

	t.Run("rejects invalid sort_by", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?sort_by=invalid", nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			CredentialType: auth.CredentialTypePlatformSession,
			WorkspaceUUID:  "ws_1",
		}))
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})

	t.Run("rejects mismatched console cursor", func(t *testing.T) {
		cursor := encodeConsoleSessionCursor(db.Session{
			UUID:      "11111111-1111-4111-8111-111111111111",
			CreatedAt: time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC),
			UpdatedAt: time.Date(2026, time.August, 6, 12, 0, 0, 0, time.UTC),
		}, db.SessionSortByCreatedAt, "desc")
		req := httptest.NewRequest(http.MethodGet, "/?sort_by=updated_at&page="+url.QueryEscape(cursor), nil)
		req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
			CredentialType: auth.CredentialTypePlatformSession,
			WorkspaceUUID:  "ws_1",
		}))
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})
}

func TestConsoleSessionCursorAndListParams(t *testing.T) {
	createdAt := time.Date(2026, time.August, 5, 12, 0, 0, 123000, time.UTC)
	updatedAt := time.Date(2026, time.August, 6, 15, 30, 0, 456000, time.UTC)
	sample := db.Session{
		UUID:      "11111111-1111-4111-8111-111111111111",
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}

	for _, sortBy := range []string{db.SessionSortByUpdatedAt, db.SessionSortByCreatedAt} {
		for _, order := range []string{"desc", "asc"} {
			encoded := encodeConsoleSessionCursor(sample, sortBy, order)
			decoded, err := decodeConsoleSessionCursor(encoded, sortBy, order)
			if err != nil {
				t.Fatalf("decodeConsoleSessionCursor(%s, %s) error = %v", sortBy, order, err)
			}
			if decoded == nil || decoded.UUID != sample.UUID {
				t.Fatalf("decoded = %+v", decoded)
			}
			if sortBy == db.SessionSortByUpdatedAt && !decoded.UpdatedAt.Equal(updatedAt) {
				t.Fatalf("updated_at = %v, want %v", decoded.UpdatedAt, updatedAt)
			}
			if sortBy == db.SessionSortByCreatedAt && !decoded.CreatedAt.Equal(createdAt) {
				t.Fatalf("created_at = %v, want %v", decoded.CreatedAt, createdAt)
			}
			otherSort := db.SessionSortByCreatedAt
			if sortBy == db.SessionSortByCreatedAt {
				otherSort = db.SessionSortByUpdatedAt
			}
			if _, err := decodeConsoleSessionCursor(encoded, otherSort, order); err == nil {
				t.Fatalf("accepted cursor with mismatched sort_by (%s -> %s)", sortBy, otherSort)
			}
			otherOrder := "asc"
			if order == "asc" {
				otherOrder = "desc"
			}
			if _, err := decodeConsoleSessionCursor(encoded, sortBy, otherOrder); err == nil {
				t.Fatalf("accepted cursor with mismatched order (%s -> %s)", order, otherOrder)
			}
		}
	}

	legacyCursor := encodeSessionCursor(sample)
	if _, err := decodeConsoleSessionCursor(legacyCursor, db.SessionSortByCreatedAt, "desc"); err == nil {
		t.Fatal("console cursor accepted legacy cursor without sort_by/order binding")
	}

	consoleReq := httptest.NewRequest(http.MethodGet, "/?statuses[]=running&agent_id=agent_1", nil)
	consoleParams, err := parseListSessionsRequest(consoleReq, "ws_1", true)
	if err != nil {
		t.Fatalf("parseListSessionsRequest console error = %v", err)
	}
	if consoleParams.SortBy != db.SessionSortByUpdatedAt || consoleParams.Order != "desc" {
		t.Fatalf("console defaults = (%s, %s), want (updated_at, desc)", consoleParams.SortBy, consoleParams.Order)
	}

	v1Req := httptest.NewRequest(http.MethodGet, "/?sort_by=updated_at&page="+url.QueryEscape(legacyCursor), nil)
	v1Params, err := parseListSessionsRequest(v1Req, "ws_1", false)
	if err != nil {
		t.Fatalf("parseListSessionsRequest v1 error = %v", err)
	}
	if v1Params.SortBy != db.SessionSortByCreatedAt || v1Params.Cursor == nil || !v1Params.Cursor.CreatedAt.Equal(createdAt) {
		t.Fatalf("v1 params = %+v, want created_at sort and legacy cursor", v1Params)
	}

	for _, consoleSort := range []string{db.SessionSortByUpdatedAt, db.SessionSortByCreatedAt} {
		consoleCursor := encodeConsoleSessionCursor(sample, consoleSort, "desc")
		v1WithConsoleCursor := httptest.NewRequest(http.MethodGet, "/?page="+url.QueryEscape(consoleCursor), nil)
		if _, err := parseListSessionsRequest(v1WithConsoleCursor, "ws_1", false); err == nil {
			t.Fatalf("v1 list accepted console %s cursor", consoleSort)
		}
	}
}

func TestConsoleContextUsage(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"oma_context_usage":null}`,
		`{"oma_context_usage":{"used":42,"capacity":100}}`,
		`{"oma_context_usage":{"used":42,"capacity":0,"system_tokens":1,"tools_tokens":0,"message_tokens":35}}`,
		`{"oma_context_usage":{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":-1,"message_tokens":35}}`,
		`{"oma_context_usage":{"used":9007199254740992,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35}}`,
	} {
		if got := consoleContextUsage(json.RawMessage(raw)); got != nil {
			t.Fatalf("unexpected context for %s", raw)
		}
	}

	raw := json.RawMessage(`{"model":"private","oma_context_usage":{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35,"prompt":"private"}}`)
	data, err := json.Marshal(consoleContextUsage(raw))
	if err != nil || string(data) != `{"used":42,"capacity":100,"system_tokens":1,"tools_tokens":0,"message_tokens":35}` {
		t.Fatalf("unexpected console response %s, error %v", data, err)
	}
}
