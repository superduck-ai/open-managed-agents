package db

import (
	"context"
	"testing"
	"time"
)

type recordingPhaseMapper struct {
	EnvironmentSandboxMapper
	calls      int
	lastParams environmentSandboxPhaseParams
}

func (m *recordingPhaseMapper) UpdatePhase(_ context.Context, params environmentSandboxPhaseParams) (int64, error) {
	m.calls++
	m.lastParams = params
	return 1, nil
}

func TestComputePhaseDeltaSplitsImplicitAutoPauseAtLeaseExpiry(t *testing.T) {
	start := time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
	leaseExp := start.Add(20 * time.Second)
	now := start.Add(120 * time.Second)

	delta := computePhaseDelta("running", SandboxPhaseIdleRunning, start, &leaseExp, nil, now)
	if delta.IdleRunningMS != 20_000 || delta.PausedMS != 100_000 {
		t.Fatalf("delta = %+v, want idle_running=20000 paused=100000", delta)
	}
	if delta.TotalMS() != 120_000 {
		t.Fatalf("total = %d, want 120000", delta.TotalMS())
	}

	toolDelta := computePhaseDelta("running", SandboxPhaseToolExecuting, start, &leaseExp, nil, now)
	if toolDelta.ToolExecutingMS != 20_000 || toolDelta.PausedMS != 100_000 {
		t.Fatalf("toolDelta = %+v, want tool_executing=20000 paused=100000", toolDelta)
	}

	portDelta := computePhaseDelta("running", SandboxPhasePortServing, start, &leaseExp, nil, now)
	if portDelta.PortServingMS != 20_000 || portDelta.PausedMS != 100_000 {
		t.Fatalf("portDelta = %+v, want port_serving=20000 paused=100000", portDelta)
	}
}

func TestComputePhaseDeltaIgnoresTerminalStatesAndBackwardsClock(t *testing.T) {
	start := time.Date(2026, time.December, 4, 10, 0, 0, 0, time.UTC)
	later := start.Add(7 * 24 * time.Hour)

	for _, tc := range []struct {
		name  string
		state string
		phase string
		now   time.Time
	}{
		{name: "unbackfilled stopped row", state: "stopped", phase: SandboxPhasePreparing, now: later},
		{name: "unbackfilled failed row", state: "failed", phase: SandboxPhasePreparing, now: later},
		{name: "terminal phase", state: "running", phase: SandboxPhaseTerminal, now: later},
		{name: "clock behind start", state: "running", phase: SandboxPhaseIdleRunning, now: start.Add(-5 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if delta := computePhaseDelta(tc.state, tc.phase, start, nil, nil, tc.now); delta.TotalMS() != 0 {
				t.Fatalf("delta = %+v, want zero", delta)
			}
		})
	}
}

func TestHasPoolMaxConnsParam(t *testing.T) {
	if hasPoolParam("postgresql://oma:pass@127.0.0.1:5432/claude_api?sslmode=disable", "pool_max_conns") {
		t.Fatal("expected false when pool_max_conns is absent")
	}
	if !hasPoolParam("postgresql://oma:pass@127.0.0.1:5432/claude_api?sslmode=disable&pool_max_conns=40", "pool_max_conns") {
		t.Fatal("expected true when pool_max_conns is explicitly configured")
	}
}

func TestSettleSandboxPhaseRowTxRequireRunningLease(t *testing.T) {
	started := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	now := started.Add(10 * time.Second)
	lease := now.Add(20 * time.Second)
	for _, tc := range []struct {
		name      string
		state     string
		lease     *time.Time
		wantCalls int
	}{
		{name: "paused without lease", state: "paused", lease: nil, wantCalls: 0},
		{name: "running without lease", state: "running", lease: nil, wantCalls: 0},
		{name: "running with lease", state: "running", lease: &lease, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapper := &recordingPhaseMapper{}
			row := environmentSandboxMapperRow{
				OrganizationUUID: "org-1",
				WorkspaceUUID:    "ws-1",
				UUID:             "sbx-1",
				State:            tc.state,
				PhaseState:       SandboxPhaseIdleRunning,
				PhaseStartedAt:   started,
				LeaseExpiresAt:   tc.lease,
			}
			delta, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
				NextState:           "running",
				NextPhase:           SandboxPhaseToolExecuting,
				RequireRunningLease: true,
			}, true)
			if err != nil {
				t.Fatalf("settleSandboxPhaseRowTx() error = %v", err)
			}
			if mapper.calls != tc.wantCalls {
				t.Fatalf("UpdatePhase calls = %d, want %d", mapper.calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 && delta.TotalMS() != 0 {
				t.Fatalf("delta = %+v, want zero", delta)
			}
			if tc.wantCalls == 1 && (mapper.lastParams.PhaseState != SandboxPhaseToolExecuting || mapper.lastParams.LeaseExpiresAt == nil || !mapper.lastParams.LeaseExpiresAt.Equal(lease)) {
				t.Fatalf("lastParams = %+v", mapper.lastParams)
			}
		})
	}
}

func TestSettleSandboxPhaseRowTxClampsMonotonicTimestamp(t *testing.T) {
	started := time.Date(2026, time.December, 6, 12, 0, 10, 0, time.UTC)
	earlier := started.Add(-5 * time.Second)
	mapper := &recordingPhaseMapper{}
	row := environmentSandboxMapperRow{
		OrganizationUUID: "org-1",
		WorkspaceUUID:    "ws-1",
		UUID:             "sbx-1",
		State:            "running",
		PhaseState:       SandboxPhaseIdleRunning,
		PhaseStartedAt:   started,
	}
	delta, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, earlier, SandboxPhaseTransition{
		NextState: "stopped",
		NextPhase: SandboxPhaseTerminal,
	}, false)
	if err != nil {
		t.Fatalf("settleSandboxPhaseRowTx() error = %v", err)
	}
	if delta.TotalMS() != 0 {
		t.Fatalf("delta = %+v, want zero", delta)
	}
	if mapper.calls != 1 {
		t.Fatalf("UpdatePhase calls = %d, want 1", mapper.calls)
	}
	if !mapper.lastParams.PhaseStartedAt.Equal(started) || !mapper.lastParams.UpdatedAt.Equal(started) {
		t.Fatalf("timestamps went backwards: phase_started_at=%v updated_at=%v want=%v", mapper.lastParams.PhaseStartedAt, mapper.lastParams.UpdatedAt, started)
	}
	if mapper.lastParams.StoppedAt == nil || !mapper.lastParams.StoppedAt.Equal(started) {
		t.Fatalf("stopped_at = %v, want %v", mapper.lastParams.StoppedAt, started)
	}
}

func TestSettleSandboxPhaseRowTxPreservesLaterLeaseExpiryAndClearsOnPauseOrStop(t *testing.T) {
	started := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	now := started.Add(5 * time.Second)
	laterLease := started.Add(35 * time.Second)
	earlierLease := started.Add(30 * time.Second)

	t.Run("out of order renewal preserves later lease expiry", func(t *testing.T) {
		mapper := &recordingPhaseMapper{}
		row := environmentSandboxMapperRow{
			OrganizationUUID: "org-1",
			WorkspaceUUID:    "ws-1",
			UUID:             "sbx-1",
			State:            "running",
			PhaseState:       SandboxPhaseToolExecuting,
			PhaseStartedAt:   started,
			LeaseExpiresAt:   &laterLease,
		}
		if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
			NextState:      "running",
			NextPhase:      SandboxPhaseToolExecuting,
			LeaseExpiresAt: &earlierLease,
		}, true); err != nil {
			t.Fatalf("settleSandboxPhaseRowTx() error = %v", err)
		}
		if mapper.lastParams.LeaseExpiresAt == nil || !mapper.lastParams.LeaseExpiresAt.Equal(laterLease) {
			t.Fatalf("lease_expires_at = %v, want preserved %v", mapper.lastParams.LeaseExpiresAt, laterLease)
		}
	})

	t.Run("pause and stop explicitly clear lease expiry", func(t *testing.T) {
		for _, nextState := range []string{"paused", "stopping", "stopped", "failed"} {
			mapper := &recordingPhaseMapper{}
			row := environmentSandboxMapperRow{
				OrganizationUUID: "org-1",
				WorkspaceUUID:    "ws-1",
				UUID:             "sbx-1",
				State:            "running",
				PhaseState:       SandboxPhaseIdleRunning,
				PhaseStartedAt:   started,
				LeaseExpiresAt:   &laterLease,
			}
			if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
				NextState:      nextState,
				LeaseExpiresAt: &earlierLease,
			}, false); err != nil {
				t.Fatalf("nextState=%s error = %v", nextState, err)
			}
			if mapper.lastParams.LeaseExpiresAt != nil {
				t.Fatalf("nextState=%s lease_expires_at = %v, want nil", nextState, mapper.lastParams.LeaseExpiresAt)
			}
		}
	})
}

func TestSettleSandboxPhaseRowTxReconcilesToolExecutingWithLiveAttempts(t *testing.T) {
	started := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	now := started.Add(5 * time.Second)
	lease := now.Add(30 * time.Second)

	t.Run("unrelated idle renewal preserves tool_executing while live attempt runs", func(t *testing.T) {
		mapper := &recordingPhaseMapper{}
		row := environmentSandboxMapperRow{
			OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", UUID: "sbx-1",
			State: "running", PhaseState: SandboxPhaseToolExecuting, PhaseStartedAt: started, LeaseExpiresAt: &lease,
		}
		if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
			NextState: "running", NextPhase: SandboxPhaseIdleRunning, LeaseExpiresAt: &lease,
		}, true); err != nil {
			t.Fatal(err)
		}
		if mapper.lastParams.PhaseState != SandboxPhaseToolExecuting {
			t.Fatalf("phase_state = %q, want tool_executing", mapper.lastParams.PhaseState)
		}
	})

	t.Run("port renewal preserves tool_executing while still updating port protection", func(t *testing.T) {
		mapper := &recordingPhaseMapper{}
		row := environmentSandboxMapperRow{
			OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", UUID: "sbx-1",
			State: "running", PhaseState: SandboxPhaseToolExecuting, PhaseStartedAt: started, LeaseExpiresAt: &lease,
		}
		if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
			NextState: "running", NextPhase: SandboxPhasePortServing, LeaseExpiresAt: &lease,
		}, true); err != nil {
			t.Fatal(err)
		}
		if mapper.lastParams.PhaseState != SandboxPhaseToolExecuting {
			t.Fatalf("phase_state = %q, want tool_executing", mapper.lastParams.PhaseState)
		}
		if mapper.lastParams.PortProtectedUntil == nil || !mapper.lastParams.PortProtectedUntil.Equal(lease) {
			t.Fatalf("port_protected_until = %v, want %v", mapper.lastParams.PortProtectedUntil, lease)
		}
	})

	t.Run("delayed heartbeat cannot restore tool_executing without live attempt", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			portUntil *time.Time
			wantPhase string
		}{
			{name: "falls back to idle_running", portUntil: nil, wantPhase: SandboxPhaseIdleRunning},
			{name: "falls back to port_serving when port protected", portUntil: &lease, wantPhase: SandboxPhasePortServing},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mapper := &recordingPhaseMapper{}
				row := environmentSandboxMapperRow{
					OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", UUID: "sbx-1",
					State: "running", PhaseState: SandboxPhaseIdleRunning, PhaseStartedAt: started,
					LeaseExpiresAt: &lease, PortProtectedUntil: tc.portUntil,
				}
				if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
					NextState: "running", NextPhase: SandboxPhaseToolExecuting, LeaseExpiresAt: &lease,
				}, false); err != nil {
					t.Fatal(err)
				}
				if mapper.lastParams.PhaseState != tc.wantPhase {
					t.Fatalf("phase_state = %q, want %q", mapper.lastParams.PhaseState, tc.wantPhase)
				}
			})
		}
	})
}

func TestSettleSandboxPhaseRowTxIdleRenewalRespectsPortProtectedUntilBoundary(t *testing.T) {
	started := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	now := started.Add(10 * time.Second)
	lease := now.Add(30 * time.Second)
	beforeDeadline := now.Add(time.Second)
	atDeadline := now
	afterDeadline := now.Add(-time.Second)

	for _, tc := range []struct {
		name      string
		portUntil *time.Time
		wantPhase string
	}{
		{name: "just before deadline keeps port_serving", portUntil: &beforeDeadline, wantPhase: SandboxPhasePortServing},
		{name: "at deadline transitions to idle_running", portUntil: &atDeadline, wantPhase: SandboxPhaseIdleRunning},
		{name: "after deadline transitions to idle_running", portUntil: &afterDeadline, wantPhase: SandboxPhaseIdleRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapper := &recordingPhaseMapper{}
			row := environmentSandboxMapperRow{
				OrganizationUUID:   "org-1",
				WorkspaceUUID:      "ws-1",
				UUID:               "sbx-port-boundary",
				State:              "running",
				PhaseState:         SandboxPhasePortServing,
				PhaseStartedAt:     started,
				LeaseExpiresAt:     &lease,
				PortProtectedUntil: tc.portUntil,
			}
			if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, row, now, SandboxPhaseTransition{
				NextState:      "running",
				NextPhase:      SandboxPhaseIdleRunning,
				LeaseExpiresAt: &lease,
			}, false); err != nil {
				t.Fatalf("settleSandboxPhaseRowTx() error = %v", err)
			}
			if mapper.lastParams.PhaseState != tc.wantPhase {
				t.Fatalf("phase_state = %q, want %q", mapper.lastParams.PhaseState, tc.wantPhase)
			}
		})
	}
}

func TestExpiredPortDeadlineSplitsAttributionAfterGeneralLeaseExtension(t *testing.T) {
	t0 := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	t29 := t0.Add(29 * time.Second)
	t30 := t0.Add(30 * time.Second)
	t31 := t0.Add(31 * time.Second)
	t59 := t0.Add(59 * time.Second)
	t70 := t0.Add(70 * time.Second)

	mapper := &recordingPhaseMapper{}
	beforeRenew := environmentSandboxMapperRow{
		OrganizationUUID:   "org-1",
		WorkspaceUUID:      "ws-1",
		UUID:               "sbx-port-split",
		State:              "running",
		PhaseState:         SandboxPhasePortServing,
		PhaseStartedAt:     t0,
		LeaseExpiresAt:     &t30,
		PortProtectedUntil: &t30,
	}
	renewDelta, err := settleSandboxPhaseRowTx(context.Background(), mapper, beforeRenew, t29, SandboxPhaseTransition{
		NextState:      "running",
		NextPhase:      SandboxPhaseIdleRunning,
		LeaseExpiresAt: &t59,
	}, false)
	if err != nil {
		t.Fatalf("settleSandboxPhaseRowTx at t=29 error = %v", err)
	}
	if renewDelta.PortServingMS != 29_000 || renewDelta.IdleRunningMS != 0 || renewDelta.PausedMS != 0 {
		t.Fatalf("t=0..29 delta = %+v, want port=29000 idle=0 paused=0", renewDelta)
	}
	if mapper.lastParams.PhaseState != SandboxPhasePortServing || mapper.lastParams.PortProtectedUntil != nil {
		t.Fatalf("t=29 params = %+v, want phase=port_serving and nil port_protected_until update", mapper.lastParams)
	}
	if mapper.lastParams.LeaseExpiresAt == nil || !mapper.lastParams.LeaseExpiresAt.Equal(t59) {
		t.Fatalf("t=29 lease_expires_at = %v, want %v", mapper.lastParams.LeaseExpiresAt, t59)
	}

	t.Run("pause at t=31 splits [29,30] port_serving and [30,31] idle_running", func(t *testing.T) {
		snapshot := sandboxPhaseSnapshotRow{
			PrevState:              "running",
			PrevPhaseState:         SandboxPhasePortServing,
			PrevPhaseStartedAt:     t29,
			PrevLeaseExpiresAt:     &t59,
			PrevPortProtectedUntil: &t30,
			DBNow:                  t31,
		}
		delta := snapshot.delta()
		if delta.PortServingMS != 1_000 || delta.IdleRunningMS != 1_000 || delta.PausedMS != 0 {
			t.Fatalf("t=29..31 delta = %+v, want port=1000 idle=1000 paused=0", delta)
		}
	})

	t.Run("running to general lease expiry at t=59 attributes [29,30] port and [30,59] idle", func(t *testing.T) {
		delta := computePhaseDelta("running", SandboxPhasePortServing, t29, &t59, &t30, t59)
		if delta.PortServingMS != 1_000 || delta.IdleRunningMS != 29_000 || delta.PausedMS != 0 {
			t.Fatalf("t=29..59 delta = %+v, want port=1000 idle=29000 paused=0", delta)
		}
	})

	t.Run("reconciliation at t=70 splits port [29,30], idle [30,59], and paused [59,70]", func(t *testing.T) {
		delta := computePhaseDelta("running", SandboxPhasePortServing, t29, &t59, &t30, t70)
		if delta.PortServingMS != 1_000 || delta.IdleRunningMS != 29_000 || delta.PausedMS != 11_000 {
			t.Fatalf("t=29..70 delta = %+v, want port=1000 idle=29000 paused=11000", delta)
		}
	})

	t.Run("interval starting after expired port deadline charges all running time to idle", func(t *testing.T) {
		delta := computePhaseDelta("running", SandboxPhasePortServing, t31, &t59, &t30, t59)
		if delta.PortServingMS != 0 || delta.IdleRunningMS != 28_000 || delta.PausedMS != 0 {
			t.Fatalf("t=31..59 delta = %+v, want port=0 idle=28000 paused=0", delta)
		}
	})

	t.Run("legacy row without port_protected_until falls back to lease_expires_at", func(t *testing.T) {
		delta := computePhaseDelta("running", SandboxPhasePortServing, t29, &t59, nil, t70)
		if delta.PortServingMS != 30_000 || delta.IdleRunningMS != 0 || delta.PausedMS != 11_000 {
			t.Fatalf("legacy t=29..70 delta = %+v, want port=30000 idle=0 paused=11000", delta)
		}
	})
}
