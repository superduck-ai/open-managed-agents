package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseChaosLoadSuite(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", chaosLoadProfile, "--seed", "42"}); err == nil {
		t.Fatal("expected error when --rps omitted for chaos-load")
	}
	s, err := parse([]string{"run", "--profile", chaosLoadProfile, "--rps", "8", "--seed", "42"})
	if err != nil {
		t.Fatalf("parse returned error: %v", err)
	}
	if s.Profile != chaosLoadProfile || s.Rate != 8 || s.Seed != 42 || s.Strategy != "production" || len(s.Tasks) != 1 {
		t.Fatalf("unexpected suite: %+v", s)
	}
}

func TestBuildChaosWavesDeterministicAndBalanced(t *testing.T) {
	w1 := buildChaosWaves(42)
	w2 := buildChaosWaves(42)
	if !reflect.DeepEqual(w1, w2) {
		t.Fatalf("buildChaosWaves not deterministic: %+v vs %+v", w1, w2)
	}
	wOther := buildChaosWaves(99)
	if reflect.DeepEqual(w1, wOther) {
		t.Fatalf("expected different schedules for different seeds")
	}
	if len(w1) != chaosLoadWaves {
		t.Fatalf("got %d waves, want %d", len(w1), chaosLoadWaves)
	}
	counts := map[string]int{}
	for _, wave := range w1 {
		if wave.Faults[0] == wave.Faults[1] {
			t.Fatalf("wave %d paired duplicate fault %s", wave.Index, wave.Faults[0])
		}
		if wave.Workers[0] == wave.Workers[1] {
			t.Fatalf("wave %d paired duplicate worker %s", wave.Index, wave.Workers[0])
		}
		counts[wave.Faults[0]]++
		counts[wave.Faults[1]]++
	}
	for _, f := range chaosFaultPool {
		if counts[f] != 2 {
			t.Fatalf("fault %s count = %d, want 2", f, counts[f])
		}
	}
}

func TestChaosLoadProofValidAndReport(t *testing.T) {
	validProof := func() *chaosLoadProof {
		return &chaosLoadProof{
			Seed:              42,
			Rate:              8,
			WavesPlanned:      6,
			WavesCompleted:    6,
			FaultsInjected:    12,
			WaveLog:           []string{"W1", "W2", "W3", "W4", "W5", "W6"},
			WorkerKills:       2,
			WorkerTerms:       2,
			NATSLeaderKills:   2,
			RedisOutages:      2,
			NetJitterWindows:  2,
			ProviderBursts:    2,
			ProviderFaultsHit: 18,
			ProxyJittered:     900,
			ProxyDropped:      12,
			ProxyRefused:      45,
			LoadTotal:         480,
			LoadVerified:      480,
			LoadMissed:        0,
			LoadRetried:       3,
			MultiTotal:        8,
			MultiVerified:     8,
			DuringCanaryMS:    220,
			AfterCanaryMS:     195,
		}
	}
	if !validProof().valid() {
		t.Fatal("expected valid chaosLoadProof")
	}
	bad := validProof()
	bad.LoadMissed = 1
	if bad.valid() {
		t.Fatal("expected invalid proof when LoadMissed > 0")
	}
	s := &suite{
		Profile: chaosLoadProfile,
		Results: []outcome{{Fault: chaosLoadProfile, ChaosLoad: validProof()}},
	}
	md := s.chaosLoadReport()
	for _, want := range []string{
		"Combinatorial chaos under sustained 8 RPS load (seed=42)",
		"Waves (6/6, faults=12)",
		"sigkill=2 sigterm=2 nats_kill=2 redis_cut=2 jitter_windows=2 provider_bursts=2",
		"480/480 verified (0 missed, retried=3)",
		"Multi-turn (4 turns): 8/8",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("report missing %q in:\n%s", want, md)
		}
	}
}
