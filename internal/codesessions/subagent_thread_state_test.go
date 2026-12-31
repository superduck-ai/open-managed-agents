package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestWorkerSubagentStateIsSessionScopedAndRetainsArchive(t *testing.T) {
	parent := "primary"
	record := db.CodeSession{OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionExternalID: "session"}
	thread := db.SessionThread{ExternalID: "child", OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionExternalID: "session", ParentThreadExternalID: &parent, Status: "idle"}
	state, err := scopedSubagentThreadState(record, thread)
	if err != nil || state.ID != "child" || state.Status != "idle" || state.Archived {
		t.Fatal(state, err)
	}
	now := time.Now()
	thread.ArchivedAt = &now
	thread.Status = "terminated"
	state, err = scopedSubagentThreadState(record, thread)
	if err != nil || !state.Archived || state.Status != "terminated" {
		t.Fatal(state, err)
	}
	for _, bad := range []string{"workspace", "session", "org", "primary", "deleted"} {
		copy := thread
		switch bad {
		case "workspace":
			copy.WorkspaceUUID = "foreign"
		case "session":
			copy.SessionExternalID = "foreign"
		case "org":
			copy.OrganizationUUID = "foreign"
		case "primary":
			copy.ParentThreadExternalID = nil
		case "deleted":
			copy.DeletedAt = &now
		}
		if _, err := scopedSubagentThreadState(record, copy); !errors.Is(err, db.ErrNotFound) {
			t.Fatal("foreign/deleted thread disclosed", bad, err)
		}
	}
}

func newSubagentThreadStateTestHandler(t *testing.T) (*Handler, string, db.CodeSession) {
	t.Helper()
	handler := NewHandler(config.Config{}, newTestService(t, nil), nil, nil)
	identity := testSessionCredentialIdentity()
	token, err := handler.service.credentials.Issue(identity)
	if err != nil {
		t.Fatal(err)
	}
	record := db.CodeSession{
		ExternalID:        identity.SessionID,
		OrganizationUUID:  identity.OrganizationUUID,
		WorkspaceUUID:     identity.WorkspaceUUID,
		SessionExternalID: identity.PublicSessionID,
	}
	handler.loadCodeSession = func(_ context.Context, codeSessionID string) (db.CodeSession, bool, error) {
		if codeSessionID != record.ExternalID {
			return db.CodeSession{}, false, nil
		}
		return record, true, nil
	}
	return handler, token, record
}

func TestHandleGetCodeSessionSubagentThread(t *testing.T) {
	parent := "primary"
	now := time.Now()
	validThread := func(record db.CodeSession) db.SessionThread {
		return db.SessionThread{
			ExternalID:             "sthr_child",
			OrganizationUUID:       record.OrganizationUUID,
			WorkspaceUUID:          record.WorkspaceUUID,
			SessionExternalID:      record.SessionExternalID,
			ParentThreadExternalID: &parent,
			Status:                 "idle",
		}
	}

	tests := []struct {
		name           string
		load           func(db.CodeSession) (db.SessionThread, error)
		wantStatus     int
		wantErrorType  string
		wantErrorMsg   string
		wantThreadID   string
		wantThreadStat string
		wantArchived   bool
	}{
		{
			name:          "missing thread returns 404",
			load:          func(db.CodeSession) (db.SessionThread, error) { return db.SessionThread{}, db.ErrNotFound },
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name: "unexpected db error returns 500",
			load: func(db.CodeSession) (db.SessionThread, error) {
				return db.SessionThread{}, errors.New("private pg failure")
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorType: "api_error",
			wantErrorMsg:  "Could not load subagent thread",
		},
		{
			name: "wrong session returns 404",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.SessionExternalID = "foreign_session"
				return thread, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name: "wrong workspace returns 404",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.WorkspaceUUID = "foreign_workspace"
				return thread, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name: "wrong org returns 404",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.OrganizationUUID = "foreign_org"
				return thread, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name: "primary thread returns 404",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.ParentThreadExternalID = nil
				return thread, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name: "deleted thread returns 404",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.DeletedAt = &now
				return thread, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name:           "active subagent thread returns 200",
			load:           func(record db.CodeSession) (db.SessionThread, error) { return validThread(record), nil },
			wantStatus:     http.StatusOK,
			wantThreadID:   "sthr_child",
			wantThreadStat: "idle",
			wantArchived:   false,
		},
		{
			name: "archived subagent thread returns 200",
			load: func(record db.CodeSession) (db.SessionThread, error) {
				thread := validThread(record)
				thread.Status = "terminated"
				thread.ArchivedAt = &now
				return thread, nil
			},
			wantStatus:     http.StatusOK,
			wantThreadID:   "sthr_child",
			wantThreadStat: "terminated",
			wantArchived:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, token, record := newSubagentThreadStateTestHandler(t)
			handler.loadSessionThread = func(context.Context, string, string, string) (db.SessionThread, error) {
				return tc.load(record)
			}
			router := chi.NewRouter()
			handler.RegisterV1Routes(router)

			request := httptest.NewRequest(http.MethodGet, "/code/sessions/"+record.ExternalID+"/worker/subagent-threads/sthr_child", nil)
			request.Header.Set("Authorization", "Bearer "+token)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.wantStatus, response.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				if response.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("cache-control = %q", response.Header().Get("Cache-Control"))
				}
				var got subagentThreadState
				if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode state: %v", err)
				}
				if got.ID != tc.wantThreadID || got.Status != tc.wantThreadStat || got.Archived != tc.wantArchived {
					t.Fatalf("state = %+v", got)
				}
				return
			}
			var errBody struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &errBody); err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if errBody.Error.Type != tc.wantErrorType || errBody.Error.Message != tc.wantErrorMsg {
				t.Fatalf("error = %+v, want (%q, %q)", errBody.Error, tc.wantErrorType, tc.wantErrorMsg)
			}
			if strings.Contains(response.Body.String(), "private pg failure") {
				t.Fatalf("leaked private error: %s", response.Body.String())
			}
		})
	}
}

func TestHandleSessionContextNotFoundReturns404(t *testing.T) {
	parent := "primary"
	tests := []struct {
		name          string
		threadHeader  string
		loadThread    func(db.CodeSession) (db.SessionThread, error)
		loadCore      func() (db.Session, bool, error)
		wantStatus    int
		wantErrorType string
		wantErrorMsg  string
	}{
		{
			name:          "missing subagent thread returns 404",
			threadHeader:  "sthr_missing",
			loadThread:    func(db.CodeSession) (db.SessionThread, error) { return db.SessionThread{}, db.ErrNotFound },
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name:         "terminated subagent thread returns 404",
			threadHeader: "sthr_terminated",
			loadThread: func(record db.CodeSession) (db.SessionThread, error) {
				return db.SessionThread{
					ExternalID:             "sthr_terminated",
					OrganizationUUID:       record.OrganizationUUID,
					WorkspaceUUID:          record.WorkspaceUUID,
					SessionExternalID:      record.SessionExternalID,
					ParentThreadExternalID: &parent,
					Status:                 "terminated",
					AgentSnapshot:          json.RawMessage(`{}`),
				}, nil
			},
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Subagent thread not found",
		},
		{
			name:         "unexpected subagent thread db error returns 500",
			threadHeader: "sthr_broken",
			loadThread: func(db.CodeSession) (db.SessionThread, error) {
				return db.SessionThread{}, errors.New("private thread failure")
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorType: "api_error",
			wantErrorMsg:  "Could not load subagent thread",
		},
		{
			name:          "missing session core returns 404",
			loadCore:      func() (db.Session, bool, error) { return db.Session{}, false, nil },
			wantStatus:    http.StatusNotFound,
			wantErrorType: "not_found_error",
			wantErrorMsg:  "Code session not found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler, token, record := newSubagentThreadStateTestHandler(t)
			if tc.loadThread != nil {
				handler.loadSessionThread = func(context.Context, string, string, string) (db.SessionThread, error) {
					return tc.loadThread(record)
				}
			}
			if tc.loadCore != nil {
				handler.loadSessionCore = func(context.Context, string, string) (db.Session, bool, error) {
					return tc.loadCore()
				}
			}
			router := chi.NewRouter()
			handler.RegisterV2Routes(router)

			request := httptest.NewRequest(http.MethodGet, "/sessions/"+record.ExternalID, nil)
			request.Header.Set("Authorization", "Bearer "+token)
			if tc.threadHeader != "" {
				request.Header.Set(runtimeThreadHeader, tc.threadHeader)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.wantStatus, response.Body.String())
			}
			var errBody struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &errBody); err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if errBody.Error.Type != tc.wantErrorType || errBody.Error.Message != tc.wantErrorMsg {
				t.Fatalf("error = %+v, want (%q, %q)", errBody.Error, tc.wantErrorType, tc.wantErrorMsg)
			}
			if strings.Contains(response.Body.String(), "private thread failure") {
				t.Fatalf("leaked private error: %s", response.Body.String())
			}
		})
	}
}
