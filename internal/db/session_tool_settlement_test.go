package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/yourbatis"
)

type toolSettlementExecutor struct {
	calls       int
	statementID string
	bound       yourbatis.BoundSQL
	failure     error
}

func (*toolSettlementExecutor) Dialect() yourbatis.Dialect { return yourbatis.DialectPostgres }
func (*toolSettlementExecutor) Query(context.Context, yourbatis.Statement, yourbatis.BoundSQL) (*sql.Rows, error) {
	return nil, errors.New("unexpected query")
}
func (e *toolSettlementExecutor) Exec(_ context.Context, statement yourbatis.Statement, bound yourbatis.BoundSQL) (sql.Result, error) {
	if statement.ID != "CodeSessionMapper.UpdateWorkerToolMetadata" && statement.ID != "CodeSessionMapper.ResetStoppedWorkerToolMetadata" {
		return nil, errors.New("unexpected mapper")
	}
	e.calls++
	e.statementID = statement.ID
	e.bound = bound
	return driver.RowsAffected(1), e.failure
}
func TestToolResultSettlementPrecedesLaterIdleInSameLockedBatch(t *testing.T) {
	for _, tc := range []struct {
		name, eventType, reference, thread string
		other, failure, offloaded          bool
		wantCalls                          int
	}{
		{name: "cancelled pending approval", eventType: "agent.tool_result", reference: "tool", thread: "primary", wantCalls: 1},
		{name: "offloaded >32 KiB tool result uses event.ToolUseID", eventType: "agent.tool_result", reference: "tool", thread: "primary", offloaded: true, wantCalls: 1},
		{name: "MCP completion", eventType: "agent.mcp_tool_result", reference: "tool", thread: "primary", wantCalls: 1},
		{name: "offloaded >32 KiB MCP result uses event.ToolUseID", eventType: "agent.mcp_tool_result", reference: "tool", thread: "primary", offloaded: true, wantCalls: 1},
		{name: "other thread remains pending", eventType: "agent.tool_result", reference: "tool", thread: "primary", other: true, wantCalls: 1},
		{name: "foreign thread result", eventType: "agent.tool_result", reference: "tool", thread: "child"},
		{name: "unknown result", eventType: "agent.tool_result", reference: "unknown", thread: "primary"},
		{name: "failed persistence retains local state", eventType: "agent.tool_result", reference: "tool", thread: "primary", failure: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"managed_agent_tool_permission_request:tool":{"public_event_id":"tool","request_id":"r","provider_tool_use_id":"provider","session_thread_id":"primary"}}`)
			if tc.other {
				raw = json.RawMessage(`{"managed_agent_tool_permission_request:tool":{"public_event_id":"tool","request_id":"r","provider_tool_use_id":"provider","session_thread_id":"primary"},"managed_agent_tool_permission_request:other":{"public_event_id":"other","request_id":"r2","provider_tool_use_id":"provider2","session_thread_id":"child"}}`)
			}
			worker := codeSessionInputStateRow{ExternalID: "code", WorkerStatus: "requires_action", WorkerExternalMetadata: raw}
			executor := &toolSettlementExecutor{}
			if tc.failure {
				executor.failure = errors.New("write failed")
			}
			var payload json.RawMessage
			var toolUseID *string
			if tc.offloaded {
				payload = json.RawMessage(`{"type":"` + tc.eventType + `","size":40000,"preview":"..."}`)
				toolUseID = &tc.reference
			} else {
				key := "tool_use_id"
				if tc.eventType == "agent.mcp_tool_result" {
					key = "mcp_tool_use_id"
				}
				payload, _ = json.Marshal(map[string]any{key: tc.reference, "is_error": true})
			}
			event := SessionEvent{EventType: tc.eventType, ThreadExternalID: &tc.thread, ToolUseID: toolUseID, Payload: payload}
			batch, err := sessionEventBatchTx(t.Context(), executor, Session{WorkspaceUUID: "workspace"}, SessionThread{ExternalID: "primary"}, &worker, event)
			if tc.failure {
				if err == nil || string(worker.WorkerExternalMetadata) != string(raw) {
					t.Fatal("failed settlement changed state")
				}
				return
			}
			if err != nil || len(batch) != 1 || executor.calls != tc.wantCalls {
				t.Fatalf("calls=%d want=%d batch=%d err=%v", executor.calls, tc.wantCalls, len(batch), err)
			}
			pending, err := maevents.PendingToolEventIDs(worker.WorkerExternalMetadata, "primary", "")
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"tool"}
			if tc.wantCalls == 1 {
				want = []string{}
			}
			if tc.other {
				want = []string{"other"}
			}
			if !reflect.DeepEqual(pending, want) {
				t.Fatalf("pending=%v want=%v", pending, want)
			}
			if tc.wantCalls == 1 {
				clear, _ := executor.bound.Args[1].Value.(bool)
				if clear == tc.other {
					t.Fatal("unrelated pending action details lost")
				}
				if executor.statementID != "CodeSessionMapper.UpdateWorkerToolMetadata" {
					t.Fatalf("ordinary settlement used %s, must not reset worker_status", executor.statementID)
				}
				if reason := statusStopReason("idle", &sessionStopReason{Type: "end_turn"}, pending); (reason.Type == "end_turn") == tc.other {
					t.Fatalf("wrong final idle reason: %v", reason)
				}
			}
		})
	}
}

func TestClearStoppedToolRequestsTxResetFlag(t *testing.T) {
	tests := []struct {
		name            string
		eventType       string
		threadID        string
		reason          *sessionStopReason
		metadata        string
		workerStatus    string
		failure         bool
		wantCalls       int
		wantClear       bool
		wantReset       bool
		wantLocalStatus string
	}{
		{
			name:            "write failure preserves local worker state",
			eventType:       "session.status_idle",
			threadID:        "primary",
			reason:          &sessionStopReason{Type: "retries_exhausted"},
			metadata:        `{}`,
			workerStatus:    "requires_action",
			failure:         true,
			wantCalls:       1,
			wantLocalStatus: "requires_action",
		},
		{
			name:            "ordinary end_turn idle skips metadata clear and reset",
			eventType:       "session.status_idle",
			threadID:        "primary",
			reason:          &sessionStopReason{Type: "end_turn"},
			metadata:        `{}`,
			workerStatus:    "requires_action",
			wantCalls:       0,
			wantLocalStatus: "requires_action",
		},
		{
			name:            "retries_exhausted with remaining child pending does not reset requires_action",
			eventType:       "session.status_idle",
			threadID:        "primary",
			reason:          &sessionStopReason{Type: "retries_exhausted"},
			metadata:        `{"managed_agent_tool_permission_request:p":{"public_event_id":"p","request_id":"r1","provider_tool_use_id":"c1","session_thread_id":"primary"},"managed_agent_tool_permission_request:c":{"public_event_id":"c","request_id":"r2","provider_tool_use_id":"c2","session_thread_id":"child"}}`,
			workerStatus:    "requires_action",
			wantCalls:       1,
			wantClear:       true,
			wantReset:       false,
			wantLocalStatus: "requires_action",
		},
		{
			name:            "retries_exhausted with already cleared keys resets stale requires_action",
			eventType:       "session.status_idle",
			threadID:        "primary",
			reason:          &sessionStopReason{Type: "retries_exhausted"},
			metadata:        `{"task_summary":"keep"}`,
			workerStatus:    "requires_action",
			wantCalls:       1,
			wantClear:       true,
			wantReset:       true,
			wantLocalStatus: "idle",
		},
		{
			name:            "session terminated clears all keys and resets stale requires_action",
			eventType:       "session.status_terminated",
			threadID:        "primary",
			metadata:        `{"managed_agent_tool_permission_request:c":{"public_event_id":"c","request_id":"r2","provider_tool_use_id":"c2","session_thread_id":"child"}}`,
			workerStatus:    "requires_action",
			wantCalls:       1,
			wantClear:       true,
			wantReset:       true,
			wantLocalStatus: "idle",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &toolSettlementExecutor{}
			if tc.failure {
				executor.failure = errors.New("update failed")
			}
			worker := codeSessionInputStateRow{
				ExternalID:             "code",
				WorkerStatus:           tc.workerStatus,
				WorkerExternalMetadata: json.RawMessage(tc.metadata),
			}
			err := clearStoppedToolRequestsTx(
				t.Context(),
				executor,
				Session{WorkspaceUUID: "workspace"},
				"primary",
				tc.threadID,
				&worker,
				tc.eventType,
				tc.reason,
			)
			if tc.failure {
				if err == nil || worker.WorkerStatus != tc.wantLocalStatus {
					t.Fatalf("err=%v status=%q", err, worker.WorkerStatus)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if executor.calls != tc.wantCalls {
				t.Fatalf("calls=%d want=%d", executor.calls, tc.wantCalls)
			}
			if worker.WorkerStatus != tc.wantLocalStatus {
				t.Fatalf("worker status=%q want=%q", worker.WorkerStatus, tc.wantLocalStatus)
			}
			if tc.wantCalls == 1 {
				gotReset := executor.statementID == "CodeSessionMapper.ResetStoppedWorkerToolMetadata"
				gotClear := gotReset
				if !gotReset {
					gotClear, _ = executor.bound.Args[1].Value.(bool)
				}
				if gotClear != tc.wantClear || gotReset != tc.wantReset {
					t.Fatalf("clear=%t reset=%t want clear=%t reset=%t (statement=%s)", gotClear, gotReset, tc.wantClear, tc.wantReset, executor.statementID)
				}
			}
		})
	}
}

func TestClearInterruptedToolRequestsTx(t *testing.T) {
	earlier := time.Date(2026, time.April, 20, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Minute)
	bothPending := `{"task_summary":"keep","managed_agent_tool_permission_request:p":{"requested_at":"2026-04-20T09:59:00Z","public_event_id":"p","request_id":"r1","provider_tool_use_id":"c1","session_thread_id":"primary"},"managed_agent_tool_permission_request:c":{"requested_at":"2026-04-20T09:59:30Z","public_event_id":"c","request_id":"r2","provider_tool_use_id":"c2","session_thread_id":"child"}}`
	newerPrimary := `{"task_summary":"keep","managed_agent_tool_permission_request:p":{"requested_at":"2026-04-20T10:01:00Z","public_event_id":"p","request_id":"r_new","provider_tool_use_id":"c_new","session_thread_id":"primary"}}`
	childOnly := `{"task_summary":"keep","managed_agent_tool_permission_request:c":{"requested_at":"2026-04-20T09:59:30Z","public_event_id":"c","request_id":"r2","provider_tool_use_id":"c2","session_thread_id":"child"}}`
	tests := []struct {
		name      string
		metadata  string
		details   string
		scopes    []CodeSessionInterruptScope
		wantCalls int
		wantClear bool
		wantHasP  bool
		wantHasC  bool
	}{
		{
			name:      "all-thread interrupt clears both keys and details without resetting worker status",
			metadata:  bothPending,
			details:   `{"request_id":"r1","tool_name":"AskUserQuestion"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "", CreatedAt: earlier}},
			wantCalls: 1,
			wantClear: true,
			wantHasP:  false,
			wantHasC:  false,
		},
		{
			name:      "child-only interrupt preserves primary key and primary details",
			metadata:  bothPending,
			details:   `{"request_id":"r1","tool_name":"AskUserQuestion"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "child", CreatedAt: earlier}},
			wantCalls: 1,
			wantClear: false,
			wantHasP:  true,
			wantHasC:  false,
		},
		{
			name:      "child-only interrupt clears child details while preserving primary key",
			metadata:  bothPending,
			details:   `{"request_id":"r2","tool_name":"Bash"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "child", CreatedAt: earlier}},
			wantCalls: 1,
			wantClear: true,
			wantHasP:  true,
			wantHasC:  false,
		},
		{
			name:      "primary-only interrupt clears primary key and matching details while preserving child key",
			metadata:  bothPending,
			details:   `{"request_id":"r1","tool_name":"AskUserQuestion"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "primary", CreatedAt: earlier}},
			wantCalls: 1,
			wantClear: true,
			wantHasP:  false,
			wantHasC:  true,
		},
		{
			name:      "primary-only interrupt when only child pending preserves child details",
			metadata:  childOnly,
			details:   `{"request_id":"r2","tool_name":"Bash"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "primary", CreatedAt: earlier}},
			wantCalls: 0,
		},
		{
			name:      "child-only interrupt with no remaining keys clears details",
			metadata:  childOnly,
			details:   `{"request_id":"r2","tool_name":"Bash"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "child", CreatedAt: earlier}},
			wantCalls: 1,
			wantClear: true,
			wantHasP:  false,
			wantHasC:  false,
		},
		{
			name:      "replayed older interrupt preserves newer approval and its details",
			metadata:  newerPrimary,
			details:   `{"request_id":"r_new","tool_name":"AskUserQuestion"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "", CreatedAt: earlier}},
			wantCalls: 0,
		},
		{
			name:      "newer interrupt clears approval requested at or before interrupt timestamp",
			metadata:  newerPrimary,
			details:   `{"request_id":"r_new","tool_name":"AskUserQuestion"}`,
			scopes:    []CodeSessionInterruptScope{{ThreadID: "primary", CreatedAt: later}},
			wantCalls: 1,
			wantClear: true,
			wantHasP:  false,
			wantHasC:  false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &toolSettlementExecutor{}
			row := codeSessionRow{
				WorkspaceUUID:               "workspace",
				ExternalID:                  "code",
				WorkerExternalMetadata:      json.RawMessage(tc.metadata),
				WorkerRequiresActionDetails: json.RawMessage(tc.details),
			}
			err := clearInterruptedToolRequestsTx(t.Context(), NewCodeSessionMapper(executor), row, "primary", tc.scopes)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if executor.calls != tc.wantCalls {
				t.Fatalf("calls=%d want=%d", executor.calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 {
				return
			}
			rawMeta, ok := executor.bound.Args[0].Value.([]byte)
			if !ok {
				t.Fatalf("metadata arg type=%T want []byte", executor.bound.Args[0].Value)
			}
			var decoded map[string]json.RawMessage
			if err := json.Unmarshal(rawMeta, &decoded); err != nil {
				t.Fatalf("unmarshal updated metadata: %v", err)
			}
			_, hasP := decoded["managed_agent_tool_permission_request:p"]
			_, hasC := decoded["managed_agent_tool_permission_request:c"]
			if hasP != tc.wantHasP || hasC != tc.wantHasC {
				t.Fatalf("hasP=%t hasC=%t want hasP=%t hasC=%t", hasP, hasC, tc.wantHasP, tc.wantHasC)
			}
			if string(decoded["task_summary"]) != `"keep"` {
				t.Fatalf("task_summary=%s want %q", decoded["task_summary"], "keep")
			}
			gotClear, _ := executor.bound.Args[1].Value.(bool)
			if gotClear != tc.wantClear || executor.statementID != "CodeSessionMapper.UpdateWorkerToolMetadata" {
				t.Fatalf("clear=%t statement=%s want clear=%t statement=UpdateWorkerToolMetadata", gotClear, executor.statementID, tc.wantClear)
			}
		})
	}
}

type atomicClaimRequestExecutor struct {
	calls int
	bound yourbatis.BoundSQL
}

func (*atomicClaimRequestExecutor) Dialect() yourbatis.Dialect { return yourbatis.DialectPostgres }
func (*atomicClaimRequestExecutor) Query(context.Context, yourbatis.Statement, yourbatis.BoundSQL) (*sql.Rows, error) {
	return nil, errors.New("unexpected query")
}
func (e *atomicClaimRequestExecutor) Exec(_ context.Context, statement yourbatis.Statement, bound yourbatis.BoundSQL) (sql.Result, error) {
	if statement.ID != "CodeSessionClaimMapper.RequestIfClaimTransport" {
		return nil, errors.New("unexpected mapper: " + statement.ID)
	}
	e.calls++
	e.bound = bound
	return driver.RowsAffected(1), nil
}

func TestRequestAtomicWorkerClaimTx(t *testing.T) {
	session := Session{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}
	active := codeSessionInputStateRow{ExternalID: "cse_1", Status: "active"}
	tests := []struct {
		name      string
		worker    codeSessionInputStateRow
		events    []SessionEvent
		wantCalls int
	}{
		{name: "custom tool result wakes claim worker atomically", worker: active, events: []SessionEvent{{EventType: "user.custom_tool_result"}}, wantCalls: 1},
		{name: "tool confirmation wakes claim worker atomically", worker: active, events: []SessionEvent{{EventType: "user.tool_confirmation"}}, wantCalls: 1},
		{name: "self-hosted tool result wakes claim worker atomically", worker: active, events: []SessionEvent{{EventType: "user.tool_result"}}, wantCalls: 1},
		{name: "unsettled interrupt wakes claim worker atomically", worker: active, events: []SessionEvent{{EventType: "user.interrupt"}}, wantCalls: 1},
		{name: "user message does not trigger control atomic claim", worker: active, events: []SessionEvent{{EventType: "user.message"}}, wantCalls: 0},
		{name: "inactive code session skipped", worker: codeSessionInputStateRow{ExternalID: "cse_1", Status: "terminated"}, events: []SessionEvent{{EventType: "user.custom_tool_result"}}, wantCalls: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &atomicClaimRequestExecutor{}
			if err := requestAtomicWorkerClaimTx(t.Context(), executor, session, tc.worker, tc.events); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if executor.calls != tc.wantCalls {
				t.Fatalf("calls=%d want=%d", executor.calls, tc.wantCalls)
			}
		})
	}
}

func TestSessionToolResultRejectsAskUserQuestionMismatch(t *testing.T) {
	primary := SessionThread{ExternalID: "sthr_primary", Status: "idle"}
	toolRef := "sevt_ask_1"
	worker := codeSessionInputStateRow{
		ExternalID:             "cse_ask",
		Status:                 "active",
		WorkerStatus:           "requires_action",
		WorkerExternalMetadata: []byte(`{"managed_agent_tool_permission_request:sevt_ask_1":{"public_event_id":"sevt_ask_1","event_type":"agent.custom_tool_use","request_id":"req_1","provider_tool_use_id":"call_1"}}`),
	}
	if accepted, err := sessionToolResultInputAccepted(primary, worker, SessionEvent{EventType: "user.tool_result", ToolUseID: &toolRef}); err != nil || accepted {
		t.Fatalf("user.tool_result targeting AskUserQuestion = (%t, %v), want (false, nil)", accepted, err)
	}
	if _, err := validateSessionInputBatch(primary, worker, []SessionEvent{{EventType: "user.tool_confirmation", ToolUseID: &toolRef}}); !errors.Is(err, ErrSessionInputConflict) {
		t.Fatalf("user.tool_confirmation targeting AskUserQuestion err = %v, want ErrSessionInputConflict", err)
	}
	if _, err := validateSessionInputBatch(primary, worker, []SessionEvent{{EventType: "user.custom_tool_result", ToolUseID: &toolRef}}); err != nil {
		t.Fatalf("user.custom_tool_result targeting AskUserQuestion err = %v, want nil", err)
	}

	childA := "sthr_child_a"
	childB := "sthr_child_b"
	childToolRef := "sevt_child_a_tool"
	childWorker := codeSessionInputStateRow{
		ExternalID:             "cse_child",
		Status:                 "active",
		WorkerStatus:           "requires_action",
		WorkerExternalMetadata: []byte(`{"managed_agent_tool_permission_request:sevt_child_a_tool":{"public_event_id":"sevt_child_a_tool","event_type":"agent.tool_use","request_id":"req_a","provider_tool_use_id":"call_a","session_thread_id":"sthr_child_a"}}`),
	}
	if accepted, err := sessionToolResultInputAccepted(primary, childWorker, SessionEvent{EventType: "user.tool_result", ToolUseID: &childToolRef, ThreadExternalID: &childB}); err != nil || accepted {
		t.Fatalf("wrong-thread user.tool_result (child B for child A) = (%t, %v), want (false, nil)", accepted, err)
	}
	if accepted, err := sessionToolResultInputAccepted(primary, childWorker, SessionEvent{EventType: "user.tool_result", ToolUseID: &childToolRef, ThreadExternalID: &childA}); err != nil || !accepted {
		t.Fatalf("matching-thread user.tool_result (child A) = (%t, %v), want (true, nil)", accepted, err)
	}
	if accepted, err := sessionToolResultInputAccepted(primary, childWorker, SessionEvent{EventType: "user.tool_result", ToolUseID: &childToolRef}); err != nil || !accepted {
		t.Fatalf("omitted-thread user.tool_result for child A = (%t, %v), want (true, nil)", accepted, err)
	}
}
