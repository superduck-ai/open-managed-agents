package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

func newQuestionResultTestHandler(t *testing.T, epoch int64) (*Handler, string, SessionCredentialIdentity) {
	t.Helper()
	service := newTestService(t, nil)
	handler := NewHandler(config.Config{}, service, nil, nil)
	identity := testSessionCredentialIdentity()
	identity.WorkerEpoch = epoch
	token, err := service.credentials.Issue(identity)
	if err != nil {
		t.Fatal(err)
	}
	return handler, token, identity
}

func TestHandleGetCodeSessionWorkerQuestionResult(t *testing.T) {
	codeID := testSessionCredentialIdentity().SessionID
	callID := "ask_call_1"
	anchorID := maevents.ToolUseEventID(codeID, callID, "")
	pendingMeta := func(toolName, threadID string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{
			toolPermissionRequestMetadataKey(anchorID): toolPermissionRequest{
				PublicEventID:   anchorID,
				EventType:       "agent.custom_tool_use",
				ToolName:        toolName,
				RequestID:       "req_1",
				ToolUseID:       callID,
				SessionThreadID: threadID,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	anchorEvent := func(eventType, name string) *db.SessionEvent {
		raw, _ := json.Marshal(map[string]any{"id": anchorID, "type": eventType, "name": name})
		return &db.SessionEvent{ExternalID: anchorID, EventType: eventType, Payload: raw}
	}
	answerEvent := func(isError bool, content []selfHostedToolContent) *db.SessionEvent {
		raw, _ := json.Marshal(userCustomToolResultPayload{
			CustomToolUseID: anchorID,
			Content:         content,
			IsError:         isError,
		})
		return &db.SessionEvent{ExternalID: "sevt_answer", EventType: "user.custom_tool_result", Payload: raw}
	}

	t.Run("rejects missing token, sandbox token, non-positive epoch, missing call_id, and epoch mismatch", func(t *testing.T) {
		handler, token, identity := newQuestionResultTestHandler(t, 2)
		router := chi.NewRouter()
		handler.RegisterV1Routes(router)

		legacyIdentity := identity
		legacyIdentity.WorkerEpoch = 0
		legacyToken, err := handler.service.credentials.Issue(legacyIdentity)
		if err != nil {
			t.Fatal(err)
		}
		sandboxToken, err := handler.service.credentials.IssueSandbox(identity, "sbx-uuid")
		if err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name       string
			query      string
			authToken  string
			wantStatus int
		}{
			{"missing token", "?worker_epoch=2&call_id=ask_1", "", http.StatusUnauthorized},
			{"legacy zero-epoch token", "?worker_epoch=2&call_id=ask_1", legacyToken, http.StatusUnauthorized},
			{"sandbox role token", "?worker_epoch=2&call_id=ask_1", sandboxToken, http.StatusUnauthorized},
			{"missing worker_epoch", "?call_id=ask_1", token, http.StatusBadRequest},
			{"zero worker_epoch", "?worker_epoch=0&call_id=ask_1", token, http.StatusBadRequest},
			{"missing call_id", "?worker_epoch=2", token, http.StatusBadRequest},
			{"mismatched worker_epoch", "?worker_epoch=3&call_id=ask_1", token, http.StatusConflict},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/code/sessions/"+codeID+"/worker/question-result"+tc.query, nil)
				if tc.authToken != "" {
					req.Header.Set("Authorization", "Bearer "+tc.authToken)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
				}
			})
		}
	})

	t.Run("maps db and blob restoration failures to non-2xx", func(t *testing.T) {
		blobID := "blob-missing"
		cases := []struct {
			name       string
			load       func() (db.CodeSessionQuestionResultState, error)
			wantStatus int
		}{
			{"epoch mismatch from db", func() (db.CodeSessionQuestionResultState, error) {
				return db.CodeSessionQuestionResultState{}, db.ErrWorkerEpochMismatch
			}, http.StatusConflict},
			{"inactive session from db", func() (db.CodeSessionQuestionResultState, error) {
				return db.CodeSessionQuestionResultState{}, db.ErrInvalidState
			}, http.StatusConflict},
			{"not found from db", func() (db.CodeSessionQuestionResultState, error) {
				return db.CodeSessionQuestionResultState{}, db.ErrNotFound
			}, http.StatusNotFound},
			{"unexpected db error", func() (db.CodeSessionQuestionResultState, error) {
				return db.CodeSessionQuestionResultState{}, errors.New("pg down")
			}, http.StatusInternalServerError},
			{"offloaded answer blob storage unavailable", func() (db.CodeSessionQuestionResultState, error) {
				ans := answerEvent(false, nil)
				ans.PayloadBlobUUID = &blobID
				return db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, Status: "active"},
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
					Answer:          ans,
				}, nil
			}, http.StatusInternalServerError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler, token, _ := newQuestionResultTestHandler(t, 2)
				previousLoader := loadCodeSessionQuestionResultState
				loadCodeSessionQuestionResultState = func(*db.DB, context.Context, string, string, string, string, int64, string) (db.CodeSessionQuestionResultState, error) {
					return tc.load()
				}
				t.Cleanup(func() { loadCodeSessionQuestionResultState = previousLoader })
				router := chi.NewRouter()
				handler.RegisterV1Routes(router)
				req := httptest.NewRequest(http.MethodGet, "/code/sessions/"+codeID+"/worker/question-result?worker_epoch=2&call_id="+callID, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
				}
			})
		}
	})

	t.Run("returns strict AskUserQuestion outcomes without leaking other tools", func(t *testing.T) {
		cases := []struct {
			name        string
			state       db.CodeSessionQuestionResultState
			wantStatus  string
			wantIsError bool
			wantInt     bool
			wantContent []selfHostedToolContent
		}{
			{
				name:       "missing anchor returns not_requested",
				state:      db.CodeSessionQuestionResultState{PrimaryThreadID: "sthr_primary"},
				wantStatus: "not_requested",
			},
			{
				name: "RequestOAuth anchor returns not_requested and never leaks OAuth payload",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("RequestOAuth", "sthr_primary")},
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "RequestOAuth"),
					Answer:          answerEvent(false, []selfHostedToolContent{{Type: "text", Text: `{"authorized":true,"secret":"nope"}`}}),
				},
				wantStatus: "not_requested",
			},
			{
				name: "pending permission entry returns pending",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("AskUserQuestion", "sthr_primary")},
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
				},
				wantStatus: "pending",
			},
			{
				name: "cleared permission entry without answer returns interrupted",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
				},
				wantStatus: "interrupted",
			},
			{
				name: "window interrupt without answer returns interrupted even if metadata not cleared yet",
				state: db.CodeSessionQuestionResultState{
					CodeSession:            db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("AskUserQuestion", "sthr_primary")},
					PrimaryThreadID:        "sthr_primary",
					Anchor:                 anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
					InterruptedAfterAnchor: true,
				},
				wantStatus: "interrupted",
			},
			{
				name: "answered question preserves content blocks and interrupted_after flag",
				state: db.CodeSessionQuestionResultState{
					CodeSession:            db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					PrimaryThreadID:        "sthr_primary",
					Anchor:                 anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
					Answer:                 answerEvent(false, []selfHostedToolContent{{Type: "text", Text: `{"answers":[]}`}, {Type: "search_result"}}),
					InterruptedAfterAnchor: true,
				},
				wantStatus:  "answered",
				wantIsError: false,
				wantInt:     true,
				wantContent: []selfHostedToolContent{{Type: "text", Text: `{"answers":[]}`}, {Type: "search_result"}},
			},
			{
				name: "declined question with empty content uses standard decline fallback",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "AskUserQuestion"),
					Answer:          answerEvent(true, nil),
				},
				wantStatus:  "answered",
				wantIsError: true,
				wantInt:     false,
				wantContent: []selfHostedToolContent{{Type: "text", Text: "User declined to answer."}},
			},
			{
				name: "configured custom tool pending returns pending",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("webhook_list", "sthr_primary")},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "webhook_list"),
				},
				wantStatus: "pending",
			},
			{
				name: "configured custom tool answered preserves text blocks",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "webhook_list"),
					Answer:          answerEvent(false, []selfHostedToolContent{{Type: "text", Text: `{"webhooks":[]}`}}),
				},
				wantStatus:  "answered",
				wantIsError: false,
				wantInt:     false,
				wantContent: []selfHostedToolContent{{Type: "text", Text: `{"webhooks":[]}`}},
			},
			{
				name: "configured custom tool answered with empty content preserves empty slice",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "webhook_list"),
					Answer:          answerEvent(false, nil),
				},
				wantStatus:  "answered",
				wantIsError: false,
				wantInt:     false,
				wantContent: []selfHostedToolContent{},
			},
			{
				name: "configured custom tool error with empty content uses custom tool fallback",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: json.RawMessage(`{}`)},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "webhook_list"),
					Answer:          answerEvent(true, nil),
				},
				wantStatus:  "answered",
				wantIsError: true,
				wantInt:     false,
				wantContent: []selfHostedToolContent{{Type: "text", Text: "Custom tool execution failed."}},
			},
			{
				name: "unconfigured custom tool returns not_requested",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("mystery_tool", "sthr_primary")},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"webhook_list","description":"List","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "mystery_tool"),
				},
				wantStatus: "not_requested",
			},
			{
				name: "RequestOAuth in legacy snapshot still returns not_requested",
				state: db.CodeSessionQuestionResultState{
					CodeSession:     db.CodeSession{ExternalID: codeID, WorkerExternalMetadata: pendingMeta("RequestOAuth", "sthr_primary")},
					AgentSnapshot:   json.RawMessage(`{"tools":[{"type":"custom","name":"RequestOAuth","description":"Legacy","input_schema":{"type":"object"}}]}`),
					PrimaryThreadID: "sthr_primary",
					Anchor:          anchorEvent("agent.custom_tool_use", "RequestOAuth"),
					Answer:          answerEvent(false, []selfHostedToolContent{{Type: "text", Text: `{"secret":"nope"}`}}),
				},
				wantStatus: "not_requested",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler, token, _ := newQuestionResultTestHandler(t, 2)
				previousLoader := loadCodeSessionQuestionResultState
				loadCodeSessionQuestionResultState = func(_ *db.DB, _ context.Context, _, _, _, _ string, epoch int64, gotAnchor string) (db.CodeSessionQuestionResultState, error) {
					if epoch != 2 || gotAnchor != anchorID {
						t.Fatalf("epoch=%d anchor=%q want 2 %q", epoch, gotAnchor, anchorID)
					}
					return tc.state, nil
				}
				t.Cleanup(func() { loadCodeSessionQuestionResultState = previousLoader })
				router := chi.NewRouter()
				handler.RegisterV1Routes(router)
				req := httptest.NewRequest(http.MethodGet, "/code/sessions/"+codeID+"/worker/question-result?worker_epoch=2&call_id="+callID, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("cache-control=%q", rec.Header().Get("Cache-Control"))
				}
				var got workerQuestionAnsweredResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if got.Status != tc.wantStatus || got.IsError != tc.wantIsError || got.InterruptedAfter != tc.wantInt {
					t.Fatalf("got=%+v want status=%s isError=%t int=%t", got, tc.wantStatus, tc.wantIsError, tc.wantInt)
				}
				if tc.wantStatus == "answered" && !reflect.DeepEqual(got.Content, tc.wantContent) {
					t.Fatalf("content=%+v want=%+v", got.Content, tc.wantContent)
				}
			})
		}
	})
}
