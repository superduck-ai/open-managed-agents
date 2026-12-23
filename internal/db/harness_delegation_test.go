package db

import (
	"encoding/json"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestDelegationPromptOwnership(t *testing.T) {
	turn := harnessTurnRow{UUID: "tool", InputEventUUID: "tool", SessionUUID: "session", ThreadUUID: "child", ParentTurnUUID: new("turn"), DelegationToolUUID: new("tool")}
	queued := harnessSessionTurnRow{State: harnessTurnClaimed, TurnUUID: "tool", SessionUUID: "session", ThreadUUID: "child", ParentTurnUUID: new("turn"), DelegationToolUUID: new("tool"), InputMessage: []byte(`{"text":" 原文\n"}`)}
	for _, mutate := range []func(*harnessSessionTurnRow){
		func(q *harnessSessionTurnRow) { q.State = harnessTurnQueued },
		func(q *harnessSessionTurnRow) { q.ThreadUUID = "sibling" },
		func(q *harnessSessionTurnRow) { q.SessionUUID = "other" },
		func(q *harnessSessionTurnRow) { q.TurnUUID = "old" },
		func(q *harnessSessionTurnRow) { q.ParentTurnUUID = new("previous") },
		func(q *harnessSessionTurnRow) { q.DelegationToolUUID = nil },
		func(q *harnessSessionTurnRow) { q.InputMessage = []byte(`{}`) },
	} {
		bad := queued
		mutate(&bad)
		if _, err := delegationPrompt(bad, turn); err == nil {
			t.Fatal("accepted invalid delegation")
		}
	}
	if got, err := delegationPrompt(queued, turn); err != nil || got != " 原文\n" {
		t.Fatalf("prompt=%q err=%v", got, err)
	}
}

func TestParentDelegationOwnership(t *testing.T) {
	primary := SessionThread{SessionUUID: "session", UUID: "root"}
	child := SessionThread{SessionUUID: "session", UUID: "child", ParentThreadUUID: &primary.UUID}
	tool := harnessToolRow{UUID: "tool", CallID: "call", SubagentThreadUUID: &child.UUID}
	for _, mutate := range []func(*SessionThread, *harnessToolRow){
		func(c *SessionThread, _ *harnessToolRow) { c.SessionUUID = "other" },
		func(c *SessionThread, _ *harnessToolRow) { c.ParentThreadUUID = new("other") },
		func(_ *SessionThread, r *harnessToolRow) { r.SubagentThreadUUID = new("sibling") },
		func(_ *SessionThread, r *harnessToolRow) { r.UUID = "old" },
		func(_ *SessionThread, r *harnessToolRow) { r.Result = new("") },
	} {
		c, r := child, tool
		mutate(&c, &r)
		if matchesParentDelegation(primary, c, r, "tool") {
			t.Fatal("accepted foreign or settled delegation")
		}
	}
	if !matchesParentDelegation(primary, child, tool, "tool") {
		t.Fatal("rejected pending delegation")
	}
}

func TestSubagentReportConsistency(t *testing.T) {
	primary, child := SessionThread{ExternalID: "primary"}, SessionThread{ExternalID: "child"}
	tool := harnessToolRow{UUID: "tool", CallID: "call"}
	for _, tc := range []struct {
		report sessioncontract.SubagentReport
		failed bool
		reason string
	}{
		{sessioncontract.RejectedSubagent("child", "denied"), true, "end_turn"},
		{sessioncontract.ExhaustedSubagent("child"), true, "retries_exhausted"},
		{sessioncontract.InterruptedSubagent(harness.ToolOutcomeUnknownText), true, HarnessInterrupted},
		{sessioncontract.InterruptedSubagent(harness.ToolAbortedBeforeDispatchText), true, HarnessInterrupted},
		{sessioncontract.CompletedSubagent("child", "done\x00\n", false), false, "end_turn"},
	} {
		report := tc.report
		events, err := harnessSubagentReportEvents(CodeSession{ExternalID: "code"}, primary, child, tool, report, time.Now())
		if err != nil || len(events) < 2 {
			t.Fatalf("events=%v err=%v", events, err)
		}
		var result struct {
			Failed  bool                `json:"is_error"`
			Content []harnessThreadText `json:"content"`
			ToolID  string              `json:"tool_use_id"`
		}
		if err := json.Unmarshal(events[len(events)-1].Payload, &result); err != nil || result.Failed != tc.failed || result.Failed != report.Failed || report.StopReason != tc.reason || result.ToolID != maevents.ToolUseEventID("code", "call", "") || len(result.Content) != 1 {
			t.Fatalf("result=%+v report=%+v err=%v", result, report, err)
		}
		if tc.reason == HarnessInterrupted {
			if len(events) != 2 || result.Content[0].Text != harnessInterruptedToolPublicText || result.Content[0].Text == report.ModelResult {
				t.Fatal("interruption leaked internal report")
			}
			continue
		}
		if len(events) != 4 || result.Content[0].Text != report.ModelResult {
			t.Fatal("tool result drift")
		}
		assertThreadPair(t, events[:2], report.Text, "agent.thread_message_received", "agent.thread_message_sent")
	}
	events, err := harnessDelegationEvents(primary, child, "tool", "inspect", false, time.Now())
	if err != nil || len(events) != 3 {
		t.Fatalf("events=%v err=%v", events, err)
	}
	assertThreadPair(t, events[1:], "inspect", "agent.thread_message_sent", "agent.thread_message_received")
}

func assertThreadPair(t *testing.T, events []SessionEvent, text, primaryKind, childKind string) {
	t.Helper()
	for i, kind := range []string{primaryKind, childKind} {
		ev := events[i]
		var msg maevents.ThreadMessage
		if err := json.Unmarshal(ev.Payload, &msg); err != nil || ev.EventType != kind || msg.Type != kind || msg.ID != ev.ExternalID || ev.ThreadExternalID == nil || msg.ThreadID != *ev.ThreadExternalID || len(msg.Content) != 1 || msg.Content[0].Text != text {
			t.Fatalf("message %d = %+v err=%v", i, msg, err)
		}
		if i == 0 && (msg.ThreadID != "primary" || msg.OriginalID != "") || i == 1 && (msg.ThreadID != "child" || msg.OriginalID != events[0].ExternalID || msg.ID != derivedStatusEventID(events[0].ExternalID, "child")) {
			t.Fatalf("misrouted event: %+v", msg)
		}
	}
}
