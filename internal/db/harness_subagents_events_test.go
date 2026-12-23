package db

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessSubagentEventCMACompatibilityFields(t *testing.T) {
	primary := SessionThread{
		ExternalID:    "sthr_primary",
		AgentSnapshot: json.RawMessage(`{"type":"agent","id":"agent_lead","name":"lead-agent"}`),
	}
	child := SessionThread{
		ExternalID:    "sthr_child",
		AgentSnapshot: json.RawMessage(`{"type":"agent","id":"agent_worker","name":"worker-agent"}`),
	}
	now := time.Now().UTC()

	delegation, err := harnessDelegationEvents(primary, child, "tool_1", "inspect files", true, now)
	if err != nil {
		t.Fatal(err)
	}
	var sawCreated, sawPrimarySent, sawChildReceived bool
	for _, event := range delegation {
		var fields map[string]any
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		switch event.EventType {
		case "session.thread_created":
			sawCreated = true
			if fields["session_thread_id"] != child.ExternalID || fields["agent_name"] != "worker-agent" {
				t.Fatalf("thread_created fields = %+v", fields)
			}
			workflowRunID, present := fields["workflow_run_id"]
			if !present || workflowRunID != nil {
				t.Fatalf("thread_created workflow_run_id = (%v, %t), want explicit null", workflowRunID, present)
			}
		case "agent.thread_message_sent":
			sawPrimarySent = true
			if fields["to_session_thread_id"] != child.ExternalID || fields["to_agent_name"] != "worker-agent" {
				t.Fatalf("delegation sent fields = %+v", fields)
			}
		case "agent.thread_message_received":
			sawChildReceived = true
			if fields["from_session_thread_id"] != primary.ExternalID || fields["from_agent_name"] != "lead-agent" {
				t.Fatalf("delegation received fields = %+v", fields)
			}
		}
	}
	if !sawCreated || !sawPrimarySent || !sawChildReceived {
		t.Fatalf("missing delegation events: created=%t sent=%t received=%t", sawCreated, sawPrimarySent, sawChildReceived)
	}

	report, err := harnessThreadMessages(primary, child, "report_1", "done", true, now)
	if err != nil {
		t.Fatal(err)
	}
	var sawPrimaryReceived, sawChildSent bool
	for _, event := range report {
		var fields map[string]any
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		switch event.EventType {
		case "agent.thread_message_received":
			sawPrimaryReceived = true
			if fields["from_session_thread_id"] != child.ExternalID || fields["from_agent_name"] != "worker-agent" {
				t.Fatalf("report received fields = %+v", fields)
			}
		case "agent.thread_message_sent":
			sawChildSent = true
			if fields["to_session_thread_id"] != primary.ExternalID || fields["to_agent_name"] != "lead-agent" {
				t.Fatalf("report sent fields = %+v", fields)
			}
		}
	}
	if !sawPrimaryReceived || !sawChildSent {
		t.Fatalf("missing report events: received=%t sent=%t", sawPrimaryReceived, sawChildSent)
	}
}

func TestHarnessChoiceEventCopies(t *testing.T) {
	primary := SessionThread{UUID: "prim-uuid", ExternalID: "sthr_primary"}
	child := SessionThread{UUID: "child-uuid", ExternalID: "sthr_child"}
	toolUseID := "sevt_call_1"
	source := SessionEvent{
		UUID:       "evt-uuid",
		ExternalID: "sevt_confirm_1",
		EventType:  "user.tool_confirmation",
		ToolUseID:  &toolUseID,
		Payload:    json.RawMessage(`{"id":"sevt_confirm_1","type":"user.tool_confirmation","tool_use_id":"sevt_call_1","result":"allow"}`),
	}
	copies, err := harnessChoiceEventCopies(source, primary, child)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 2 {
		t.Fatalf("len(copies) = %d, want 2", len(copies))
	}
	if copies[0].CrossPostedCopy || copies[0].ExternalID != source.ExternalID || copies[0].ThreadExternalID != nil {
		t.Fatalf("primary copy = %+v", copies[0])
	}
	if !copies[1].CrossPostedCopy || copies[1].ExternalID == source.ExternalID || copies[1].ThreadExternalID == nil || *copies[1].ThreadExternalID != child.ExternalID {
		t.Fatalf("child copy = %+v", copies[1])
	}
	var mirrorPayload map[string]any
	if err := json.Unmarshal(copies[1].Payload, &mirrorPayload); err != nil {
		t.Fatal(err)
	}
	if mirrorPayload["id"] != copies[1].ExternalID || mirrorPayload["tool_use_id"] != toolUseID || mirrorPayload["result"] != "allow" {
		t.Fatalf("mirror payload = %+v", mirrorPayload)
	}
	single, err := harnessChoiceEventCopies(source, primary, primary)
	if err != nil || len(single) != 1 {
		t.Fatalf("primary-only copies = %+v, %v", single, err)
	}
}

func TestHarnessSubagentResultTextMaxTokensNotice(t *testing.T) {
	plain := sessioncontract.CompletedSubagent("sthr_child", "partial report", false)
	if plain.ModelResult != "Subagent sthr_child:\npartial report" {
		t.Fatalf("plain = %q", plain.ModelResult)
	}

	flagged := sessioncontract.CompletedSubagent("sthr_child", "partial report", true)
	if !strings.HasPrefix(flagged.ModelResult, "Subagent sthr_child:\npartial report") || !strings.HasSuffix(flagged.ModelResult, sessioncontract.SubagentMaxTokensNotice) {
		t.Fatalf("flagged = %q", flagged.ModelResult)
	}

	oversized := sessioncontract.CompletedSubagent("sthr_child", strings.Repeat("a", sessioncontract.HarnessToolResultMaxBytes+256), true).ModelResult
	if len(oversized) > sessioncontract.HarnessToolResultMaxBytes {
		t.Fatalf("oversized len = %d, want <= %d", len(oversized), sessioncontract.HarnessToolResultMaxBytes)
	}
	if !strings.Contains(oversized, "\n[Subagent report truncated]") || !strings.HasSuffix(oversized, sessioncontract.SubagentMaxTokensNotice) {
		t.Fatalf("oversized tail missing markers: %q", oversized[len(oversized)-160:])
	}

	primary := SessionThread{
		ExternalID:    "sthr_primary",
		AgentSnapshot: json.RawMessage(`{"type":"agent","id":"agent_lead","name":"lead-agent"}`),
	}
	child := SessionThread{
		ExternalID:    "sthr_child",
		AgentSnapshot: json.RawMessage(`{"type":"agent","id":"agent_worker","name":"worker-agent"}`),
	}
	events, err := harnessSubagentReportEvents(
		CodeSession{ExternalID: "cs_1"},
		primary,
		child,
		harnessToolRow{UUID: "tool-1", CallID: "call_1"},
		flagged,
		time.Now().UTC(),
	)
	if err != nil {
		t.Fatal(err)
	}
	var sawReceived, sawIdle, sawToolResult bool
	for _, ev := range events {
		var payload map[string]any
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		switch ev.EventType {
		case "agent.thread_message_received":
			sawReceived = true
			raw, _ := json.Marshal(payload["content"])
			if strings.Contains(string(raw), "max output token limit") || !strings.Contains(string(raw), "partial report") {
				t.Fatalf("thread_message_received content should preserve raw report = %s", raw)
			}
		case "session.thread_status_idle":
			sawIdle = true
			stopReason, _ := payload["stop_reason"].(map[string]any)
			if stopReason["type"] != "end_turn" {
				t.Fatalf("thread_status_idle stop_reason = %+v, want end_turn", stopReason)
			}
		case "agent.tool_result":
			sawToolResult = true
			if isErr, _ := payload["is_error"].(bool); isErr {
				t.Fatalf("agent.tool_result is_error = true, want false")
			}
			raw, _ := json.Marshal(payload["content"])
			if !strings.Contains(string(raw), "max output token limit") {
				t.Fatalf("agent.tool_result content missing max_tokens notice = %s", raw)
			}
		}
	}
	if !sawReceived || !sawIdle || !sawToolResult {
		t.Fatalf("missing report events: received=%t idle=%t tool_result=%t", sawReceived, sawIdle, sawToolResult)
	}
}
