package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
)

func validOOMProofFixture() oomProof {
	return oomProof{
		ContainerName:          "oma-bench-1234-w4-oom",
		ContainerMemoryLimitMB: oomContainerMemoryMB,
		SurvivorGOMEMLIMIT:     oomSurvivorMemoryLimit,
		OOMKilled:              true,
		OOMExitCode:            137,
		OOMAt:                  time.Unix(100, 0),
		VictimHandoffEpoch:     2,
		VictimTakeoverPID:      2001,
		VictimRecoveryMS:       31200,
		SpikeRecovered:         true,
		SpikeHandoffEpoch:      2,
		SurvivorsIntact:        true,
		BeforeRSSKiB:           170000,
		PeakRSSKiB:             260000,
		AfterRSSKiB:            220000,
		PeakMemoryCacheBytes:   8 << 20,
		PeakDiskCacheBytes:     4 << 20,
		DuringCanaryMS:         180,
		AfterCanaryMS:          175,
		MultiTurnVerified:      6,
		PayloadBytes:           oomPayloadBytes,
		LoadRate:               6,
		LoadTotal:              270,
		LoadVerified:           270,
		LoadMissed:             0,
	}
}

func TestOOMProof(t *testing.T) {
	base := validOOMProofFixture()
	if !base.valid() {
		t.Fatal("expected valid oom proof")
	}
	var nilProof *oomProof
	if nilProof.valid() {
		t.Fatal("accepted nil oom proof")
	}
	for _, mutate := range []func(*oomProof){
		func(p *oomProof) { p.ContainerName = "" },
		func(p *oomProof) { p.ContainerMemoryLimitMB = 0 },
		func(p *oomProof) { p.SurvivorGOMEMLIMIT = "" },
		func(p *oomProof) { p.OOMKilled = false },
		func(p *oomProof) { p.OOMExitCode = 1 },
		func(p *oomProof) { p.OOMAt = time.Time{} },
		func(p *oomProof) { p.VictimHandoffEpoch = 1 },
		func(p *oomProof) { p.VictimTakeoverPID = 0 },
		func(p *oomProof) { p.VictimRecoveryMS = 0 },
		func(p *oomProof) { p.SpikeRecovered = false },
		func(p *oomProof) { p.SpikeHandoffEpoch = 1 },
		func(p *oomProof) { p.SurvivorsIntact = false },
		func(p *oomProof) { p.BeforeRSSKiB = 0 },
		func(p *oomProof) { p.PeakRSSKiB = 0 },
		func(p *oomProof) { p.AfterRSSKiB = 0 },
		func(p *oomProof) { p.PeakMemoryCacheBytes = 0 },
		func(p *oomProof) { p.PeakMemoryCacheBytes = 3*tiered.DefaultMemoryMaxBytes + 1 },
		func(p *oomProof) { p.PeakDiskCacheBytes = 0 },
		func(p *oomProof) { p.DuringCanaryMS = 0 },
		func(p *oomProof) { p.AfterCanaryMS = 0 },
		func(p *oomProof) { p.MultiTurnVerified = 5 },
		func(p *oomProof) { p.PayloadBytes = 1024 },
		func(p *oomProof) { p.LoadVerified-- },
		func(p *oomProof) { p.LoadMissed = 1 },
	} {
		candidate := validOOMProofFixture()
		mutate(&candidate)
		if candidate.valid() {
			t.Fatalf("accepted invalid oom proof: %+v", candidate)
		}
	}
}

func TestOOMPlan(t *testing.T) {
	for _, bad := range [][]string{
		{"run", "--profile", "oom"},
		{"run", "--profile", "oom", "--rps", "6", "--rounds", "2"},
		{"run", "--profile", "oom", "--rps", "6", "--strategy", "quorum"},
		{"run", "--profile", "oom", "--rps", "6", "--case", "oom"},
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("accepted invalid args %v", bad)
		}
	}
	s, err := parse([]string{"run", "--profile", "oom", "--rps", "6", "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != oomProfile {
		t.Fatalf("valid oom plan rejected: %+v err=%v", s, err)
	}
}

func TestLargePayloadTask(t *testing.T) {
	p := largePayloadTask("abcdef01", "baseline", 3, oomPayloadBytes)
	if len(p.Inputs) != 3 || len(p.Expected) != 3 {
		t.Fatalf("unexpected turns: %+v", p)
	}
	var history []message
	for i := range p.Inputs {
		if len(p.Inputs[i]) <= oomPayloadBytes {
			t.Fatalf("input %d length %d too small", i, len(p.Inputs[i]))
		}
		rawInput, err := json.Marshal(p.Inputs[i])
		if err != nil {
			t.Fatal(err)
		}
		history = append(history, message{Role: "user", Content: rawInput})
		id, answer, err := derive(history)
		if err != nil || id != "abcdef01" || answer != p.Expected[i] {
			t.Fatalf("turn %d derive=(%q,%q,%v) want=%q", i+1, id, answer, err, p.Expected[i])
		}
		rawAnswer, _ := json.Marshal(answer)
		history = append(history, message{Role: "assistant", Content: rawAnswer})
	}
}
