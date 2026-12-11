package observability

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestProjectSpansToNativePageMultiStepAndLiveTurn(t *testing.T) {
	base := int64(1700000000000)
	hits := []map[string]any{
		{
			"span_id":                      "turn1",
			"operation_name":               "oma.session.turn",
			"span_status":                  "OK",
			"start_time":                   json.Number("1700000000000000000"),
			"end_time":                     json.Number("1700000005000000000"),
			"oma_turn":                     json.Number("1"),
			"oma_turn_segment_kind":        "final",
			"oma_session_turn_stop_reason": "end_turn",
			"oma_system_instructions":      "# Platform rules\n\n# Agent instructions\nBe concise.",
			"gen_ai_system_instructions":   `[{"type":"text","content":"Be concise."}]`,
			"oma_request_tools":            `[{"name":"Bash","description":"Run shell","parameters":{"type":"object"}}]`,
			"oma_input_text":               "Run pwd",
			"gen_ai_input_messages":        `[{"role":"user","parts":[{"type":"text","content":"Run pwd"}]}]`,
		},
		{
			"span_id":           "comp1",
			"operation_name":    "oma.compaction",
			"span_status":       "OK",
			"start_time":        json.Number("1700000000100000000"),
			"end_time":          json.Number("1700000000200000000"),
			"oma_turn":          json.Number("1"),
			"oma_step":          json.Number("1"),
			"oma_compaction_ok": true,
		},
		{
			"span_id":                  "req1-fail",
			"operation_name":           "oma.model_request",
			"span_status":              "ERROR",
			"start_time":               json.Number("1700000000300000000"),
			"end_time":                 json.Number("1700000000400000000"),
			"oma_turn":                 json.Number("1"),
			"oma_step":                 json.Number("1"),
			"oma_attempt":              json.Number("1"),
			"oma_model_request_status": "error",
			"error_type":               "rate_limit_error",
		},
		{
			"span_id":                              "req1-ok",
			"operation_name":                       "oma.model_request",
			"span_status":                          "OK",
			"start_time":                           json.Number("1700000000500000000"),
			"end_time":                             json.Number("1700000001000000000"),
			"oma_turn":                             json.Number("1"),
			"oma_step":                             json.Number("1"),
			"oma_attempt":                          json.Number("2"),
			"gen_ai_request_model":                 "deepseek-chat",
			"gen_ai_provider_name":                 "deepseek",
			"oma_model_request_status":             "ok",
			"oma_model_request_ttft_ms":            json.Number("120"),
			"gen_ai_usage_input_tokens":            json.Number("100"),
			"gen_ai_usage_output_tokens":           json.Number("25"),
			"gen_ai_usage_cache_read_input_tokens": json.Number("80"),
			"oma_output_text":                      "Checking directory.",
			"gen_ai_output_messages":               `[{"role":"assistant","parts":[{"type":"text","content":"Checking directory."}]}]`,
			"oma_model_request_reasoning":          "Need to inspect cwd.",
			"oma_model_request_tool_calls":         `[{"id":"call_1","name":"bash","arguments":"{\"command\":\"pwd\"}"}]`,
			"oma_context_messages":                 `[{"kind":"runtime-reminder","text":"2026-12-10"}]`,
		},
		{
			"span_id":                    "tool1",
			"operation_name":             "oma.tool_use bash",
			"gen_ai_operation_name":      "execute_tool",
			"span_status":                "OK",
			"start_time":                 json.Number("1700000001100000000"),
			"end_time":                   json.Number("1700000001500000000"),
			"oma_turn":                   json.Number("1"),
			"oma_step":                   json.Number("1"),
			"gen_ai_tool_name":           "bash",
			"oma_tool_raw_name":          "bash",
			"gen_ai_tool_call_id":        "call_1",
			"gen_ai_tool_call_arguments": `{"command":"pwd"}`,
			"oma_tool_result_content":    "/workspace",
			"oma_tool_is_error":          false,
		},
		{
			"span_id":                  "req2-live",
			"operation_name":           "oma.model_request",
			"span_status":              "OK",
			"start_time":               json.Number("1700000006000000000"),
			"end_time":                 json.Number("1700000006500000000"),
			"oma_turn":                 json.Number("2"),
			"oma_step":                 json.Number("1"),
			"oma_attempt":              json.Number("1"),
			"gen_ai_request_model":     "deepseek-chat",
			"gen_ai_provider_name":     "deepseek",
			"oma_model_request_status": "ok",
			"oma_output_text":          "Still running",
		},
	}

	page, err := projectSpansToNativePage("cs_01", -1, hits)
	if err != nil {
		t.Fatalf("projectSpansToNativePage: %v", err)
	}
	var header struct {
		Version         int    `json:"version"`
		ID              string `json:"id"`
		CreatedAt       int64  `json:"createdAt"`
		DelegationDepth int    `json:"delegationDepth"`
	}
	if err := json.Unmarshal(page.Header, &header); err != nil {
		t.Fatalf("unmarshal header: %v", err)
	}
	if header.Version != 4 || header.ID != "cs_01" || header.CreatedAt != base || header.DelegationDepth != 0 {
		t.Fatalf("unexpected header: %+v", header)
	}

	wantTypes := []string{
		"turn/start",
		"system/message",
		"request/header",
		"user/message",
		"step/start",
		"compaction/start",
		"compaction/end",
		"assistant/attempt",
		"developer/message",
		"assistant/message",
		"tool/call",
		"tool/result",
		"step/end",
		"turn/end",
		"turn/start",
		"step/start",
		"assistant/message",
		"step/end",
	}
	if len(page.Events) != len(wantTypes) {
		t.Fatalf("event count = %d, want %d", len(page.Events), len(wantTypes))
	}
	for i, raw := range page.Events {
		var ev nativeEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("event %d decode: %v", i, err)
		}
		if ev.Seq == nil || *ev.Seq != int64(i) {
			t.Fatalf("event %d seq = %v, want %d", i, ev.Seq, i)
		}
		if ev.Type != wantTypes[i] {
			t.Fatalf("event %d type = %q, want %q", i, ev.Type, wantTypes[i])
		}
	}
	if page.NextSeq != int64(len(wantTypes)-1) || page.HasMore {
		t.Fatalf("unexpected cursor state: nextSeq=%d hasMore=%v", page.NextSeq, page.HasMore)
	}

	paged, err := projectSpansToNativePage("cs_01", 10, hits)
	if err != nil {
		t.Fatalf("cursor page: %v", err)
	}
	if len(paged.Events) != len(wantTypes)-11 || paged.NextSeq != int64(len(wantTypes)-1) {
		t.Fatalf("unexpected cursor slice len=%d nextSeq=%d", len(paged.Events), paged.NextSeq)
	}
}

func TestProjectSpansToNativePageChildThreadAndInterrupted(t *testing.T) {
	hits := []map[string]any{
		{
			"span_id":                      "turn-child",
			"operation_name":               "oma.session.turn",
			"span_status":                  "UNSET",
			"start_time":                   json.Number("1700000000000000000"),
			"end_time":                     json.Number("1700000001000000000"),
			"oma_turn":                     json.Number("1"),
			"oma_thread_child":             true,
			"oma_turn_segment_kind":        "final",
			"oma_session_turn_stop_reason": "interrupted",
		},
	}
	page, err := projectSpansToNativePage("sthr_child", -1, hits)
	if err != nil {
		t.Fatalf("projectSpansToNativePage: %v", err)
	}
	var header struct {
		DelegationDepth int `json:"delegationDepth"`
	}
	if err := json.Unmarshal(page.Header, &header); err != nil {
		t.Fatal(err)
	}
	if header.DelegationDepth != 1 {
		t.Fatalf("delegationDepth = %d, want 1", header.DelegationDepth)
	}
	if len(page.Events) != 2 {
		t.Fatalf("events = %d, want 2", len(page.Events))
	}
	var turnEnd struct {
		Type string `json:"type"`
		Data struct {
			Reason struct {
				Kind string `json:"kind"`
			} `json:"reason"`
		} `json:"data"`
	}
	if err := json.Unmarshal(page.Events[1], &turnEnd); err != nil {
		t.Fatal(err)
	}
	if turnEnd.Type != "turn/end" || turnEnd.Data.Reason.Kind != "aborted" {
		t.Fatalf("unexpected turn/end: %+v", turnEnd)
	}
}

func TestServicePageRoutesCloudHarnessToSpanPage(t *testing.T) {
	var seenPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		seenPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"hits":[{"span_id":"turn1","operation_name":"oma.session.turn","span_status":"OK","start_time":1700000000000000000,"end_time":1700000002000000000,"oma_turn":1,"oma_turn_segment_kind":"final","oma_session_turn_stop_reason":"end_turn"}]}`))
	}))
	defer server.Close()

	backend := NewOpenObserve(config.OpenObserveConfig{
		BaseURL:      server.URL,
		Organization: "default",
		LogsStream:   "oma_dsh",
		SpansStream:  "oma_agent_spans",
	}, server.Client())
	store := &fakeStore{
		sessions: map[string]bool{"sess_1": true},
		runtimes: map[string]string{"sess_1": sessioncontract.CloudHarnessRuntime},
		codeSessions: []db.CodeSessionSegment{
			{ExternalID: "cs_1", CreatedAt: segmentBase},
		},
	}
	svc := New(backend, store)
	window := Window{Start: segmentBase, End: segmentBase.Add(time.Hour)}
	page, err := svc.Page(context.Background(), Scope{OrganizationUUID: "org", WorkspaceUUID: "ws"}, window, Target{SessionID: "sess_1"}, -1)
	if err != nil {
		t.Fatalf("svc.Page: %v", err)
	}
	if seenPath != "/api/default/_search?type=traces" {
		t.Fatalf("expected type=traces query, got %q", seenPath)
	}
	if page.Segment != "cs_1" || len(page.Events) != 2 {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestProjectSpansContextSourceMetadata(t *testing.T) {
	hits := []map[string]any{
		{
			"span_id":              "req-skill",
			"operation_name":       "oma.model_request",
			"span_status":          "OK",
			"start_time":           json.Number("1700000000500000000"),
			"end_time":             json.Number("1700000001000000000"),
			"oma_turn":             json.Number("1"),
			"oma_step":             json.Number("1"),
			"oma_attempt":          json.Number("1"),
			"oma_output_text":      "Using pdf skill.",
			"oma_context_messages": `[{"kind":"skill-catalog","form":"catalog","update":true,"incomplete":true,"entries":[{"name":"pdf","description":"Read PDF"}],"text":"<system-reminder>skills</system-reminder>"}]`,
		},
	}

	page, err := projectSpansToNativePage("cs_skill", -1, hits)
	if err != nil {
		t.Fatalf("projectSpansToNativePage: %v", err)
	}
	var found bool
	for _, raw := range page.Events {
		var ev nativeEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		if ev.Type != "developer/message" {
			continue
		}
		found = true
		var payload struct {
			Message struct {
				Role    string           `json:"role"`
				Source  map[string]any   `json:"source"`
				Content []map[string]any `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("decode developer/message: %v", err)
		}
		if payload.Message.Role != "developer" {
			t.Fatalf("role = %q, want developer", payload.Message.Role)
		}
		wantSource := map[string]any{
			"kind":       "skill-catalog",
			"form":       "catalog",
			"update":     true,
			"incomplete": true,
			"entries": []any{
				map[string]any{"name": "pdf", "description": "Read PDF"},
			},
		}
		if !reflect.DeepEqual(payload.Message.Source, wantSource) {
			t.Fatalf("source = %#v, want %#v", payload.Message.Source, wantSource)
		}
		wantContent := []map[string]any{
			{"type": "text", "text": "<system-reminder>skills</system-reminder>"},
		}
		if !reflect.DeepEqual(payload.Message.Content, wantContent) {
			t.Fatalf("content = %#v, want %#v", payload.Message.Content, wantContent)
		}
	}
	if !found {
		t.Fatal("developer/message event not found")
	}
}
