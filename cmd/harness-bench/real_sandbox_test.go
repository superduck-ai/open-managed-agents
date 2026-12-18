package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseRealSandboxProfile(t *testing.T) {
	s, err := parse([]string{"run", "--profile", realSandboxProfile, "--seed", "42"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tasks) != 1 || s.Tasks[0].Fault != realSandboxProfile {
		t.Fatalf("unexpected suite %+v", s)
	}
	for _, args := range [][]string{
		{"run", "--profile", realSandboxProfile, "--strategy", "quorum"},
		{"run", "--profile", realSandboxProfile, "--case", "F01"},
		{"run", "--profile", realSandboxProfile, "--rps", "6"},
		{"run", "--profile", realSandboxProfile, "--recovery-only"},
	} {
		if _, err := parse(args); err == nil {
			t.Errorf("accepted invalid args %v", args)
		}
	}
}

func TestExtractRealSandboxTurnResults(t *testing.T) {
	p := task("ab1234", realSandboxLifecycleFault, 2)
	u1, _ := json.Marshal([]block{{Type: "text", Text: p.Inputs[0]}})
	r1, _ := json.Marshal([]modelPart{{Type: "tool_result", ToolID: "t1", Content: json.RawMessage(`"ok"`), Failed: false}})
	u2, _ := json.Marshal([]block{{Type: "text", Text: p.Inputs[1]}})
	r2, _ := json.Marshal([]modelPart{{Type: "tool_result", ToolID: "t2", Content: json.RawMessage(`"lost"`), Failed: true}})

	turn, results, err := extractRealSandboxTurnResults(p.ID, []message{
		{Role: "user", Content: u1},
		{Role: "user", Content: r1},
		{Role: "assistant", Content: json.RawMessage(`"done"`)},
		{Role: "user", Content: u2},
		{Role: "user", Content: r2},
	})
	if err != nil || turn != 2 || len(results) != 1 || !results[0].Failed || results[0].ToolID != "t2" {
		t.Fatalf("unexpected turn=%d results=%+v err=%v", turn, results, err)
	}
}

func validRealSandboxProofSample() *realSandboxProof {
	return &realSandboxProof{
		E2BURL:                    realSandboxDefaultURL,
		Template:                  realSandboxDefaultTemplate,
		LifecycleSandboxID:        "sbx-life-1",
		LifecycleToolCalls:        4,
		LifecycleSideEffects:      1,
		LifecycleSandboxReused:    true,
		LifecycleArchiveReclaimed: true,
		WorkerCrashSandboxID:      "sbx-crash-2",
		WorkerCrashDeadPID:        2001,
		WorkerCrashNewPID:         2002,
		WorkerCrashEpoch:          2,
		WorkerCrashAttempt:        1,
		WorkerCrashSideEffects:    1,
		WorkerCrashRecoveryMS:     8200,
		ContainerKillDeadID:       "sbx-dead-3",
		ContainerKillNewID:        "sbx-new-4",
		ContainerKillTurn1Failed:  true,
		ContainerKillDetectMS:     61200,
		ContainerKillReprovision:  true,
		ContainerKillNewContentOK: true,
		AfterCanaryMS:             145,
		OrphanContainers:          0,
	}
}

func TestRealSandboxProofValidationAndReport(t *testing.T) {
	p := validRealSandboxProofSample()
	if !p.valid() {
		t.Fatal("expected valid proof")
	}
	for name, mutate := range map[string]func(*realSandboxProof){
		"no-reuse":         func(x *realSandboxProof) { x.LifecycleSandboxReused = false },
		"no-reclaim":       func(x *realSandboxProof) { x.LifecycleArchiveReclaimed = false },
		"dup-side-effect":  func(x *realSandboxProof) { x.WorkerCrashSideEffects = 2 },
		"multi-attempt":    func(x *realSandboxProof) { x.WorkerCrashAttempt = 2 },
		"same-worker":      func(x *realSandboxProof) { x.WorkerCrashNewPID = x.WorkerCrashDeadPID },
		"same-container":   func(x *realSandboxProof) { x.ContainerKillNewID = x.ContainerKillDeadID },
		"no-kill-fail":     func(x *realSandboxProof) { x.ContainerKillTurn1Failed = false },
		"no-reprovision":   func(x *realSandboxProof) { x.ContainerKillReprovision = false },
		"orphan-container": func(x *realSandboxProof) { x.OrphanContainers = 1 },
	} {
		clone := validRealSandboxProofSample()
		mutate(clone)
		if clone.valid() {
			t.Errorf("%s unexpectedly valid", name)
		}
	}

	s := &suite{
		Profile:  realSandboxProfile,
		Strategy: "production",
		Tasks:    []plan{{ID: "rs01", Fault: realSandboxProfile, Turns: 1}},
		Results:  []outcome{{ID: "rs01", Fault: realSandboxProfile, RealSandbox: p, CanaryMS: []int64{145}, Hit: true}},
	}
	if err := s.checkRealSandbox(); err != nil {
		t.Fatalf("checkRealSandbox: %v", err)
	}
	report := s.realSandboxReport()
	for _, want := range []string{"sbx-life-1", "reused=true", "archive_reclaimed=true", "attempt=1 side_effects=1", "reprovisioned=true", "Orphans=0"} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q: %s", want, report)
		}
	}
}
