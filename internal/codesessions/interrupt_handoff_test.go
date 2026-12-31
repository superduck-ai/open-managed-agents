package codesessions

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestPendingToolPermissionRevalidationAndInterruptScopes(t *testing.T) {
	expected := toolPermissionRequest{
		PublicEventID:   "sevt_tool_1",
		EventType:       "agent.custom_tool_use",
		ToolName:        "AskUserQuestion",
		RequestID:       "req_1",
		ToolUseID:       "ask_1",
		SessionThreadID: "sthr_primary",
	}
	if samePendingToolPermissionRequest(expected, toolPermissionRequest{
		PublicEventID: "sevt_tool_1", EventType: "agent.custom_tool_use", RequestID: "req_other", ToolUseID: "ask_1", SessionThreadID: "",
	}, "sthr_primary") {
		t.Fatal("mismatched request_id must fail revalidation")
	}
	if samePendingToolPermissionRequest(expected, toolPermissionRequest{
		PublicEventID: "sevt_tool_1", EventType: "agent.tool_use", RequestID: "req_1", ToolUseID: "ask_1", SessionThreadID: "",
	}, "sthr_primary") {
		t.Fatal("mismatched event_type must fail revalidation")
	}
	if samePendingToolPermissionRequest(expected, toolPermissionRequest{
		PublicEventID: "sevt_tool_1", EventType: "agent.custom_tool_use", RequestID: "req_1", ToolUseID: "ask_1", SessionThreadID: "sthr_child",
	}, "sthr_primary") {
		t.Fatal("mismatched thread owner must fail revalidation")
	}
	if !samePendingToolPermissionRequest(expected, toolPermissionRequest{
		PublicEventID: "sevt_tool_1", EventType: "agent.custom_tool_use", RequestID: "req_1", ToolUseID: "ask_1", SessionThreadID: "",
	}, "sthr_primary") {
		t.Fatal("empty thread owner should normalize to primary thread")
	}

	if control, err := decodeWorkerControlRequestPayload(json.RawMessage(`{"type":"control_request","request":{"subtype":"interrupt"}}`)); err != nil || control.Request.Subtype != "interrupt" || control.SessionThreadID != "" {
		t.Fatalf("all-thread interrupt = (%+v, %v)", control, err)
	}
	if control, err := decodeWorkerControlRequestPayload(json.RawMessage(`{"type":"control_request","session_thread_id":"cse_1","request":{"subtype":"interrupt"}}`)); err != nil || control.Request.Subtype != "interrupt" || control.SessionThreadID != "cse_1" {
		t.Fatalf("root interrupt = (%+v, %v)", control, err)
	}
	t1 := time.Date(2026, time.April, 20, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	got := normalizeInterruptScopes([]db.CodeSessionInterruptScope{
		{ThreadID: "cse_1", CreatedAt: t1},
		{ThreadID: "sthr_child", CreatedAt: t1},
		{ThreadID: "cse_1", CreatedAt: t2},
	}, "cse_1", "sthr_primary")
	want := []db.CodeSessionInterruptScope{
		{ThreadID: "sthr_primary", CreatedAt: t2},
		{ThreadID: "sthr_child", CreatedAt: t1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized scopes = %+v want %+v", got, want)
	}
	gotAll := normalizeInterruptScopes([]db.CodeSessionInterruptScope{
		{ThreadID: "sthr_child", CreatedAt: t1},
		{ThreadID: "", CreatedAt: t2},
	}, "cse_1", "sthr_primary")
	wantAll := []db.CodeSessionInterruptScope{
		{ThreadID: "sthr_child", CreatedAt: t1},
		{ThreadID: "", CreatedAt: t2},
	}
	if !reflect.DeepEqual(gotAll, wantAll) {
		t.Fatalf("all-thread scopes = %+v want %+v", gotAll, wantAll)
	}
}
