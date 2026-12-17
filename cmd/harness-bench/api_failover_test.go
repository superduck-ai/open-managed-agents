package main

import (
	"testing"
	"time"
)

func validAPIFailoverProofFixture() apiFailoverProof {
	down := time.Unix(100, 0)
	return apiFailoverProof{
		PrimaryPID:              101,
		PeerPID:                 102,
		RestartedPID:            103,
		PrimaryExited:           true,
		Down:                    down,
		Restarted:               down.Add(10 * time.Second),
		OutboxPublisherPID:      102,
		OutboxTakenOver:         true,
		OutboxTakeoverMS:        2100,
		SSEDisconnected:         true,
		SSEBefore:               3,
		SSEAfter:                14,
		SSETotal:                17,
		DuringCanaryMS:          120,
		AfterCanaryMS:           110,
		PrimaryHandled:          24,
		PrimaryErrors:           10,
		PeerHandled:             246,
		CrossInstanceIdempotent: 24,
		LoadRate:                6,
		LoadTotal:               270,
		LoadVerified:            270,
		LoadMissed:              0,
	}
}

func TestAPIFailoverProof(t *testing.T) {
	base := validAPIFailoverProofFixture()
	if !base.valid() {
		t.Fatal("expected valid proof")
	}
	var nilProof *apiFailoverProof
	if nilProof.valid() {
		t.Fatal("accepted nil proof")
	}
	for _, mutate := range []func(*apiFailoverProof){
		func(p *apiFailoverProof) { p.PrimaryPID = 0 },
		func(p *apiFailoverProof) { p.RestartedPID = p.PrimaryPID },
		func(p *apiFailoverProof) { p.PeerPID = p.RestartedPID },
		func(p *apiFailoverProof) { p.PrimaryExited = false },
		func(p *apiFailoverProof) { p.Down = time.Time{} },
		func(p *apiFailoverProof) { p.Restarted = p.Down },
		func(p *apiFailoverProof) { p.OutboxTakenOver = false },
		func(p *apiFailoverProof) { p.OutboxPublisherPID = p.PrimaryPID },
		func(p *apiFailoverProof) { p.OutboxTakeoverMS = -1 },
		func(p *apiFailoverProof) { p.SSEDisconnected = false },
		func(p *apiFailoverProof) { p.SSEBefore = 0; p.SSETotal = p.SSEAfter },
		func(p *apiFailoverProof) { p.SSEAfter = 0; p.SSETotal = p.SSEBefore },
		func(p *apiFailoverProof) { p.SSETotal-- },
		func(p *apiFailoverProof) { p.DuringCanaryMS = 0 },
		func(p *apiFailoverProof) { p.AfterCanaryMS = 0 },
		func(p *apiFailoverProof) { p.PrimaryHandled = 0 },
		func(p *apiFailoverProof) { p.PrimaryErrors = 0 },
		func(p *apiFailoverProof) { p.PeerHandled = 0 },
		func(p *apiFailoverProof) { p.CrossInstanceIdempotent = 0 },
		func(p *apiFailoverProof) { p.LoadVerified-- },
		func(p *apiFailoverProof) { p.LoadMissed = 1 },
	} {
		candidate := validAPIFailoverProofFixture()
		mutate(&candidate)
		if candidate.valid() {
			t.Fatalf("accepted invalid proof: %+v", candidate)
		}
	}
}

func TestAPIFailoverPlan(t *testing.T) {
	for _, bad := range [][]string{
		{"run", "--profile", "api-failover"},
		{"run", "--profile", "api-failover", "--rps", "6", "--rounds", "2"},
		{"run", "--profile", "api-failover", "--rps", "6", "--strategy", "quorum"},
		{"run", "--profile", "api-failover", "--rps", "6", "--case", "api-failover"},
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("accepted invalid args %v", bad)
		}
	}
	s, err := parse([]string{"run", "--profile", "api-failover", "--rps", "6", "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != apiFailoverProfile {
		t.Fatalf("valid api-failover plan rejected: %+v err=%v", s, err)
	}
}
