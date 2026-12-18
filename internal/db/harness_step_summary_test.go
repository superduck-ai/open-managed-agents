package db

import "testing"

func TestHarnessStepSummary(t *testing.T) {
	key := harnessThreadKey{UUID: "thread"}
	event := SessionEvent{EventType: "agent.thread_context_compacted"}
	s := HarnessStepSummary{ThreadID: "thread", Summary: "checkpoint", UpToSeq: 8}
	for _, events := range [][]SessionEvent{nil, {event, event}, {{EventType: "agent.message"}}} {
		if s.validFor(key, events) {
			t.Fatal(events)
		}
	}
	for _, modify := range []func(*HarnessStepSummary){
		func(v *HarnessStepSummary) { v.ThreadID = "another" },
		func(v *HarnessStepSummary) { v.UpToSeq = 0 },
		func(v *HarnessStepSummary) { v.Summary = "" },
	} {
		bad := s
		modify(&bad)
		if bad.validFor(key, []SessionEvent{event}) {
			t.Fatal(bad)
		}
	}
	if !s.validFor(key, []SessionEvent{event}) {
		t.Fatal("valid summary rejected")
	}
}

func TestShouldConfirmHarnessModelInput(t *testing.T) {
	if !shouldConfirmHarnessModelInput(HarnessModelStart, nil) {
		t.Fatal("HarnessModelStart should always confirm input")
	}
	if !shouldConfirmHarnessModelInput(HarnessModelThinking, []SessionEvent{{EventType: "span.model_request_start"}}) {
		t.Fatal("HarnessModelThinking with span.model_request_start should confirm input")
	}
	if shouldConfirmHarnessModelInput(HarnessModelThinking, []SessionEvent{{EventType: "agent.thinking"}}) {
		t.Fatal("HarnessModelThinking without span.model_request_start should not confirm input")
	}
	if shouldConfirmHarnessModelInput(HarnessModelThinking, []SessionEvent{{EventType: "span.model_request_end"}}) {
		t.Fatal("HarnessModelThinking with only span.model_request_end should not confirm input")
	}
	if shouldConfirmHarnessModelInput(HarnessModelEnd, []SessionEvent{{EventType: "span.model_request_start"}}) {
		t.Fatal("HarnessModelEnd should not confirm input")
	}
}
