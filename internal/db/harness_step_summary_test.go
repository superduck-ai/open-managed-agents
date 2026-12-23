package db

import (
	"errors"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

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

func TestFilterValidToolPruneTargetsVersionGuard(t *testing.T) {
	valid, err := filterValidToolPruneTargets([]harness.ToolPruneTarget{
		{EntrySeq: 3, MessageID: "result", Marker: harness.DefaultToolPruneMarker, CallID: "c1", HeadChars: 10, TailChars: 5, PrunerVersion: harness.CurrentToolPruneVersion},
	}, 1, 5)
	if err != nil || len(valid) != 1 || valid[0].PrunerVersion != harness.CurrentToolPruneVersion || valid[0].Marker != harness.DefaultToolPruneMarker {
		t.Fatalf("filterValidToolPruneTargets = (%+v, %v)", valid, err)
	}
	for _, version := range []int{-1, 0, harness.CurrentToolPruneVersion + 1} {
		if _, err := filterValidToolPruneTargets([]harness.ToolPruneTarget{
			{EntrySeq: 3, MessageID: "result", Marker: harness.DefaultToolPruneMarker, CallID: "c1", HeadChars: 10, TailChars: 5, PrunerVersion: version},
		}, 1, 5); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("PrunerVersion %d err = %v, want ErrInvalidState", version, err)
		}
	}
}
