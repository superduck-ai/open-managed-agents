package harnessworker

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStatusTrackerWritesClaimsAndRemovesOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ctl", "worker-2.json")
	tracker := NewStatusTracker(path, 4321, 2)
	tracker.MarkStarting()
	state := readTestRuntimeState(t, path)
	if state.PID != 4321 || state.Instance != 2 || state.Ready {
		t.Fatalf("unexpected starting state: %+v", state)
	}

	tracker.MarkReady("harness-worker-host-2-4321", "88000000-0000-0000-0000-000000000002")
	var activity loopActivity
	first := deliveryLoop{activity: &activity, id: 1, status: tracker}
	second := deliveryLoop{activity: &activity, id: 2, status: tracker}
	first.logClaim(t.Context(), slog.New(slog.DiscardHandler), slog.String("session_id", "sesn_b"), slog.String("turn_id", "turn_2"))
	second.logClaim(t.Context(), slog.New(slog.DiscardHandler), slog.String("session_id", "sesn_a"), slog.String("turn_id", "turn_1"))

	state = readTestRuntimeState(t, path)
	if !state.Ready || state.ActiveLoops != 2 {
		t.Fatalf("unexpected claimed state: %+v", state)
	}
	if !slices.Equal(state.ActiveSessions, []string{"sesn_a", "sesn_b"}) {
		t.Fatalf("active sessions = %v, want [sesn_a sesn_b]", state.ActiveSessions)
	}
	if !slices.Equal(state.ActiveTurns, []string{"turn_1", "turn_2"}) {
		t.Fatalf("active turns = %v, want [turn_1 turn_2]", state.ActiveTurns)
	}

	first.finish(t.Context(), slog.New(slog.DiscardHandler), nil)
	tracker.RecordMCPStart("call_1", "sesn_c", "turn_3")
	state = readTestRuntimeState(t, path)
	if state.ActiveLoops != 1 || state.ActiveMCPCalls != 1 || !slices.Equal(state.ActiveSessions, []string{"sesn_a", "sesn_c"}) {
		t.Fatalf("unexpected state after finish and mcp start: %+v", state)
	}
	tracker.RecordMCPFinish("call_1")
	state = readTestRuntimeState(t, path)
	if state.ActiveMCPCalls != 0 || !slices.Equal(state.ActiveSessions, []string{"sesn_a"}) {
		t.Fatalf("unexpected state after mcp finish: %+v", state)
	}

	tracker.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected status file removal on close, got %v", err)
	}
}

func readTestRuntimeState(t *testing.T, path string) RuntimeState {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state RuntimeState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state
}
