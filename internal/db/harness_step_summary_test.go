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
