package db

import (
	"encoding/json"
	"testing"
	"time"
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
