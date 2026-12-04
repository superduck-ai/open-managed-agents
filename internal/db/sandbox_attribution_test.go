package db

import (
	"testing"
	"time"
)

func TestComputePhaseDeltaSplitsImplicitAutoPauseAtLeaseExpiry(t *testing.T) {
	start := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	leaseExp := start.Add(20 * time.Second)
	now := start.Add(120 * time.Second)

	delta := computePhaseDelta(SandboxPhaseIdleRunning, start, &leaseExp, now)
	if delta.IdleRunningMS != 20_000 || delta.PausedMS != 100_000 {
		t.Fatalf("delta = %+v, want idle_running=20000 paused=100000", delta)
	}
	if delta.TotalMS() != 120_000 {
		t.Fatalf("total = %d, want 120000", delta.TotalMS())
	}
}

func TestSandboxAttributionProjectedAtAccountsForEveryMillisecond(t *testing.T) {
	created := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	leaseExp := created.Add(25 * time.Second)
	attr := SandboxAttribution{
		CreatedAt:       created,
		State:           "running",
		PhaseState:      SandboxPhaseIdleRunning,
		PhaseStartedAt:  created.Add(5 * time.Second),
		PreparingMS:     1_200,
		ToolExecutingMS: 3_800,
		LeaseExpiresAt:  &leaseExp,
	}
	now := created.Add(65 * time.Second)
	projected := attr.ProjectedAt(now)
	if projected.State != "paused" || projected.PhaseState != SandboxPhasePaused {
		t.Fatalf("projected state/phase = %s/%s, want paused/paused", projected.State, projected.PhaseState)
	}
	if projected.IdleRunningMS != 20_000 || projected.PausedMS != 40_000 {
		t.Fatalf("projected = %+v, want idle_running=20000 paused=40000", projected)
	}
	if projected.TotalMS() != now.Sub(created).Milliseconds() {
		t.Fatalf("total attribution %d ms != wall lifetime %d ms", projected.TotalMS(), now.Sub(created).Milliseconds())
	}
}

func TestSandboxAttributionEffectiveUtilization(t *testing.T) {
	empty := SandboxAttribution{}
	if empty.BilledRunningMS() != 0 || empty.EffectiveUtilization() != 0 {
		t.Fatalf("empty attribution = %d / %.4f", empty.BilledRunningMS(), empty.EffectiveUtilization())
	}
	attr := SandboxAttribution{
		PreparingMS:     10,
		ToolExecutingMS: 4750,
		PortServingMS:   50,
		IdleRunningMS:   170,
		PausedMS:        45000,
		StoppingMS:      20,
	}
	if attr.BilledRunningMS() != 5000 {
		t.Fatalf("billed running = %d, want 5000", attr.BilledRunningMS())
	}
	util := attr.EffectiveUtilization()
	if util < 0.959 || util > 0.961 {
		t.Fatalf("effective utilization = %.4f, want 0.96", util)
	}
}

func TestSandboxAttributionFailedStateStopsProjection(t *testing.T) {
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	attr := SandboxAttribution{
		State:          "failed",
		PhaseState:     SandboxPhasePreparing,
		PhaseStartedAt: started,
		PreparingMS:    300,
	}
	projected := attr.ProjectedAt(started.Add(5 * time.Minute))
	if projected.PreparingMS != 300 || projected.PhaseState != SandboxPhaseTerminal {
		t.Fatalf("failed sandbox continued projecting preparing_ms: %+v", projected)
	}
}

func TestHasPoolMaxConnsParam(t *testing.T) {
	if hasPoolMaxConnsParam("postgresql://oma:pass@127.0.0.1:5432/claude_api?sslmode=disable") {
		t.Fatal("expected false when pool_max_conns is absent")
	}
	if !hasPoolMaxConnsParam("postgresql://oma:pass@127.0.0.1:5432/claude_api?sslmode=disable&pool_max_conns=40") {
		t.Fatal("expected true when pool_max_conns is explicitly configured")
	}
}
