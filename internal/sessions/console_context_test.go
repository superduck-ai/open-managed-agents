package sessions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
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

func TestConsoleRoutesPaginateEqualUpdatedAtOppositeCreatedAtAndWorkspaceScope(t *testing.T) {
	base := time.Date(2026, time.August, 1, 10, 0, 0, 0, time.UTC)
	sameUpdated := base.Add(2 * time.Hour)
	olderUpdated := base.Add(1 * time.Hour)
	allSessions := []db.Session{
		{
			UUID:                  "50000000-0000-4000-8000-000000000001",
			ExternalID:            "sesn_tie_low_uuid",
			OrganizationUUID:      "org_1",
			WorkspaceUUID:         "ws_1",
			EnvironmentExternalID: "env_1",
			AgentSnapshot:         json.RawMessage(`{"id":"agent_1","version":1}`),
			Status:                "idle",
			CreatedAt:             base.Add(20 * time.Minute),
			UpdatedAt:             sameUpdated,
		},
		{
			UUID:                  "50000000-0000-4000-8000-000000000002",
			ExternalID:            "sesn_tie_high_uuid",
			OrganizationUUID:      "org_1",
			WorkspaceUUID:         "ws_1",
			EnvironmentExternalID: "env_1",
			AgentSnapshot:         json.RawMessage(`{"id":"agent_1","version":1}`),
			Status:                "idle",
			CreatedAt:             base.Add(10 * time.Minute),
			UpdatedAt:             sameUpdated,
		},
		{
			UUID:                  "50000000-0000-4000-8000-000000000003",
			ExternalID:            "sesn_newest_created_oldest_updated",
			OrganizationUUID:      "org_1",
			WorkspaceUUID:         "ws_1",
			EnvironmentExternalID: "env_1",
			AgentSnapshot:         json.RawMessage(`{"id":"agent_1","version":1}`),
			Status:                "idle",
			CreatedAt:             base.Add(30 * time.Minute),
			UpdatedAt:             olderUpdated,
		},
		{
			UUID:                  "50000000-0000-4000-8000-000000000004",
			ExternalID:            "sesn_other_workspace",
			OrganizationUUID:      "org_1",
			WorkspaceUUID:         "ws_other",
			EnvironmentExternalID: "env_2",
			AgentSnapshot:         json.RawMessage(`{"id":"agent_2","version":1}`),
			Status:                "idle",
			CreatedAt:             base.Add(40 * time.Minute),
			UpdatedAt:             sameUpdated.Add(time.Hour),
		},
	}

	h := &Handler{
		errorAdapter: httpapi.NewErrorAdapter(nil),
		listSessionResources: func(context.Context, string, string) ([]db.SessionResource, error) {
			return nil, nil
		},
		listSessionsPage: func(_ context.Context, params db.ListSessionsPageParams) ([]db.Session, bool, error) {
			byUpdated := params.SortBy == db.SessionSortByUpdatedAt
			desc := params.Order != "asc"
			keyTime := func(s db.Session) time.Time {
				if byUpdated {
					return s.UpdatedAt
				}
				return s.CreatedAt
			}
			var filtered []db.Session
			for _, item := range allSessions {
				if item.WorkspaceUUID != params.WorkspaceUUID {
					continue
				}
				if params.Cursor != nil {
					cursorTime := params.Cursor.CreatedAt
					if byUpdated {
						cursorTime = params.Cursor.UpdatedAt
					}
					itemTime := keyTime(item)
					if desc {
						if itemTime.After(cursorTime) || (itemTime.Equal(cursorTime) && item.UUID >= params.Cursor.UUID) {
							continue
						}
					} else {
						if itemTime.Before(cursorTime) || (itemTime.Equal(cursorTime) && item.UUID <= params.Cursor.UUID) {
							continue
						}
					}
				}
				filtered = append(filtered, item)
			}
			slices.SortFunc(filtered, func(a, b db.Session) int {
				ta, tb := keyTime(a), keyTime(b)
				cmp := ta.Compare(tb)
				if cmp == 0 {
					cmp = strings.Compare(a.UUID, b.UUID)
				}
				if desc {
					return -cmp
				}
				return cmp
			})
			hasMore := len(filtered) > params.Limit
			if hasMore {
				filtered = filtered[:params.Limit]
			}
			return filtered, hasMore, nil
		},
	}

	routes := h.ConsoleRoutes()
	collectAll := func(query string) []string {
		var ids []string
		cursor := ""
		for range 10 {
			target := "/?limit=1"
			if query != "" {
				target += "&" + query
			}
			if cursor != "" {
				target += "&page=" + url.QueryEscape(cursor)
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req = req.WithContext(auth.WithPrincipal(req.Context(), auth.Principal{
				CredentialType: auth.CredentialTypePlatformSession,
				WorkspaceUUID:  "ws_1",
			}))
			w := httptest.NewRecorder()
			routes.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d: %s", target, w.Code, w.Body.String())
			}
			var body pageResponse[sessionResponse]
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			for _, item := range body.Data {
				ids = append(ids, item.ID)
			}
			if body.NextPage == nil {
				return ids
			}
			cursor = *body.NextPage
		}
		t.Fatalf("pagination did not terminate for query %q", query)
		return nil
	}

	gotUpdated := collectAll("")
	wantUpdated := []string{"sesn_tie_high_uuid", "sesn_tie_low_uuid", "sesn_newest_created_oldest_updated"}
	if !slices.Equal(gotUpdated, wantUpdated) {
		t.Fatalf("updated_at desc ids = %v, want %v", gotUpdated, wantUpdated)
	}

	gotCreated := collectAll("sort_by=created_at")
	wantCreated := []string{"sesn_newest_created_oldest_updated", "sesn_tie_low_uuid", "sesn_tie_high_uuid"}
	if !slices.Equal(gotCreated, wantCreated) {
		t.Fatalf("created_at desc ids = %v, want %v", gotCreated, wantCreated)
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
