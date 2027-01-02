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

func testPhaseRow(state, phase string, started time.Time, lease, portUntil *time.Time) environmentSandboxMapperRow {
	return environmentSandboxMapperRow{
		OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", UUID: "sbx-1",
		State: state, PhaseState: phase, PhaseStartedAt: started, LeaseExpiresAt: lease, PortProtectedUntil: portUntil,
	}
}

func TestComputePhaseDelta(t *testing.T) {
	t0 := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	t20, t29, t30, t31, t59, t70, t120 := t0.Add(20*time.Second), t0.Add(29*time.Second), t0.Add(30*time.Second), t0.Add(31*time.Second), t0.Add(59*time.Second), t0.Add(70*time.Second), t0.Add(120*time.Second)

	for _, tc := range []struct {
		name             string
		state, phase     string
		start            time.Time
		lease, portUntil *time.Time
		now              time.Time
		want             SandboxPhaseDelta
	}{
		{"idle implicit auto-pause", "running", SandboxPhaseIdleRunning, t0, &t20, nil, t120, SandboxPhaseDelta{IdleRunningMS: 20_000, PausedMS: 100_000}},
		{"tool implicit auto-pause", "running", SandboxPhaseToolExecuting, t0, &t20, nil, t120, SandboxPhaseDelta{ToolExecutingMS: 20_000, PausedMS: 100_000}},
		{"port implicit auto-pause", "running", SandboxPhasePortServing, t0, &t20, nil, t120, SandboxPhaseDelta{PortServingMS: 20_000, PausedMS: 100_000}},
		{"unbackfilled stopped", "stopped", SandboxPhasePreparing, t0, nil, nil, t0.Add(7 * 24 * time.Hour), SandboxPhaseDelta{}},
		{"unbackfilled failed", "failed", SandboxPhasePreparing, t0, nil, nil, t0.Add(7 * 24 * time.Hour), SandboxPhaseDelta{}},
		{"terminal phase", "running", SandboxPhaseTerminal, t0, nil, nil, t0.Add(7 * 24 * time.Hour), SandboxPhaseDelta{}},
		{"clock behind start", "running", SandboxPhaseIdleRunning, t0, nil, nil, t0.Add(-5 * time.Second), SandboxPhaseDelta{}},
		{"port pause at t=31 splits port/idle", "running", SandboxPhasePortServing, t29, &t59, &t30, t31, SandboxPhaseDelta{PortServingMS: 1_000, IdleRunningMS: 1_000}},
		{"port running to lease expiry t=59", "running", SandboxPhasePortServing, t29, &t59, &t30, t59, SandboxPhaseDelta{PortServingMS: 1_000, IdleRunningMS: 29_000}},
		{"port reconcile t=70 splits 3 buckets", "running", SandboxPhasePortServing, t29, &t59, &t30, t70, SandboxPhaseDelta{PortServingMS: 1_000, IdleRunningMS: 29_000, PausedMS: 11_000}},
		{"interval starting after port deadline", "running", SandboxPhasePortServing, t31, &t59, &t30, t59, SandboxPhaseDelta{IdleRunningMS: 28_000}},
		{"legacy nil port_protected_until", "running", SandboxPhasePortServing, t29, &t59, nil, t70, SandboxPhaseDelta{PortServingMS: 30_000, PausedMS: 11_000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := computePhaseDelta(tc.state, tc.phase, tc.start, tc.lease, tc.portUntil, tc.now)
			if got != tc.want {
				t.Fatalf("delta = %+v, want %+v", got, tc.want)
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

func TestSettleSandboxPhaseRowTx(t *testing.T) {
	t0 := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	now := t0.Add(10 * time.Second)
	lease := now.Add(30 * time.Second)
	laterLease := now.Add(35 * time.Second)
	beforePort, atPort, afterPort := now.Add(time.Second), now, now.Add(-time.Second)

	for _, tc := range []struct {
		name           string
		row            environmentSandboxMapperRow
		at             time.Time
		input          SandboxPhaseTransition
		hasRunningTool bool
		wantCalls      int
		wantPhase      string
		wantLease      *time.Time
		wantPort       *time.Time
		wantStoppedAt  *time.Time
	}{
		{
			name:  "require_running_lease_skips_paused",
			row:   testPhaseRow("paused", SandboxPhaseIdleRunning, t0, nil, nil),
			at:    now,
			input: SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, RequireRunningLease: true},
		},
		{
			name:  "require_running_lease_skips_running_without_lease",
			row:   testPhaseRow("running", SandboxPhaseIdleRunning, t0, nil, nil),
			at:    now,
			input: SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, RequireRunningLease: true},
		},
		{
			name:           "require_running_lease_updates_running_with_lease",
			row:            testPhaseRow("running", SandboxPhaseIdleRunning, t0, &lease, nil),
			at:             now,
			input:          SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, RequireRunningLease: true},
			hasRunningTool: true,
			wantCalls:      1, wantPhase: SandboxPhaseToolExecuting, wantLease: &lease,
		},
		{
			name:      "clamps_monotonic_timestamp",
			row:       testPhaseRow("running", SandboxPhaseIdleRunning, now, nil, nil),
			at:        now.Add(-5 * time.Second),
			input:     SandboxPhaseTransition{NextState: "stopped", NextPhase: SandboxPhaseTerminal},
			wantCalls: 1, wantPhase: SandboxPhaseTerminal, wantStoppedAt: &now,
		},
		{
			name:           "out_of_order_renewal_preserves_later_lease",
			row:            testPhaseRow("running", SandboxPhaseToolExecuting, t0, &laterLease, nil),
			at:             now,
			input:          SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, LeaseExpiresAt: &lease},
			hasRunningTool: true,
			wantCalls:      1, wantPhase: SandboxPhaseToolExecuting, wantLease: &laterLease,
		},
		{
			name:           "idle_renewal_preserves_tool_executing_while_live",
			row:            testPhaseRow("running", SandboxPhaseToolExecuting, t0, &lease, nil),
			at:             now,
			input:          SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseIdleRunning, LeaseExpiresAt: &lease},
			hasRunningTool: true,
			wantCalls:      1, wantPhase: SandboxPhaseToolExecuting, wantLease: &lease,
		},
		{
			name:           "port_renewal_preserves_tool_executing_and_sets_port_protection",
			row:            testPhaseRow("running", SandboxPhaseToolExecuting, t0, &lease, nil),
			at:             now,
			input:          SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhasePortServing, LeaseExpiresAt: &lease},
			hasRunningTool: true,
			wantCalls:      1, wantPhase: SandboxPhaseToolExecuting, wantLease: &lease, wantPort: &lease,
		},
		{
			name:      "delayed_heartbeat_falls_back_to_idle_running",
			row:       testPhaseRow("running", SandboxPhaseIdleRunning, t0, &lease, nil),
			at:        now,
			input:     SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, LeaseExpiresAt: &lease},
			wantCalls: 1, wantPhase: SandboxPhaseIdleRunning, wantLease: &lease,
		},
		{
			name:      "delayed_heartbeat_falls_back_to_port_serving",
			row:       testPhaseRow("running", SandboxPhaseIdleRunning, t0, &lease, &lease),
			at:        now,
			input:     SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseToolExecuting, LeaseExpiresAt: &lease},
			wantCalls: 1, wantPhase: SandboxPhasePortServing, wantLease: &lease,
		},
		{
			name:      "port_boundary_before_keeps_port_serving",
			row:       testPhaseRow("running", SandboxPhasePortServing, t0, &lease, &beforePort),
			at:        now,
			input:     SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseIdleRunning, LeaseExpiresAt: &lease},
			wantCalls: 1, wantPhase: SandboxPhasePortServing, wantLease: &lease,
		},
		{
			name:      "port_boundary_at_transitions_to_idle",
			row:       testPhaseRow("running", SandboxPhasePortServing, t0, &lease, &atPort),
			at:        now,
			input:     SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseIdleRunning, LeaseExpiresAt: &lease},
			wantCalls: 1, wantPhase: SandboxPhaseIdleRunning, wantLease: &lease,
		},
		{
			name:      "port_boundary_after_transitions_to_idle",
			row:       testPhaseRow("running", SandboxPhasePortServing, t0, &lease, &afterPort),
			at:        now,
			input:     SandboxPhaseTransition{NextState: "running", NextPhase: SandboxPhaseIdleRunning, LeaseExpiresAt: &lease},
			wantCalls: 1, wantPhase: SandboxPhaseIdleRunning, wantLease: &lease,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapper := &recordingPhaseMapper{}
			delta, err := settleSandboxPhaseRowTx(context.Background(), mapper, tc.row, tc.at, tc.input, tc.hasRunningTool)
			if err != nil {
				t.Fatalf("settleSandboxPhaseRowTx() error = %v", err)
			}
			if mapper.calls != tc.wantCalls {
				t.Fatalf("UpdatePhase calls = %d, want %d", mapper.calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 {
				if delta.TotalMS() != 0 {
					t.Fatalf("delta = %+v, want zero", delta)
				}
				return
			}
			if mapper.lastParams.PhaseState != tc.wantPhase {
				t.Fatalf("phase_state = %q, want %q", mapper.lastParams.PhaseState, tc.wantPhase)
			}
			if tc.wantLease != nil && (mapper.lastParams.LeaseExpiresAt == nil || !mapper.lastParams.LeaseExpiresAt.Equal(*tc.wantLease)) {
				t.Fatalf("lease_expires_at = %v, want %v", mapper.lastParams.LeaseExpiresAt, tc.wantLease)
			}
			if tc.wantPort != nil && (mapper.lastParams.PortProtectedUntil == nil || !mapper.lastParams.PortProtectedUntil.Equal(*tc.wantPort)) {
				t.Fatalf("port_protected_until = %v, want %v", mapper.lastParams.PortProtectedUntil, tc.wantPort)
			}
			if tc.wantStoppedAt != nil {
				if delta.TotalMS() != 0 || !mapper.lastParams.PhaseStartedAt.Equal(*tc.wantStoppedAt) || mapper.lastParams.StoppedAt == nil || !mapper.lastParams.StoppedAt.Equal(*tc.wantStoppedAt) {
					t.Fatalf("monotonic clamp params=%+v delta=%+v", mapper.lastParams, delta)
				}
			}
		})
	}

	t.Run("pause_and_stop_clear_lease_expiry", func(t *testing.T) {
		for _, nextState := range []string{"paused", "stopping", "stopped", "failed"} {
			mapper := &recordingPhaseMapper{}
			if _, err := settleSandboxPhaseRowTx(context.Background(), mapper, testPhaseRow("running", SandboxPhaseIdleRunning, t0, &laterLease, nil), now, SandboxPhaseTransition{
				NextState: nextState, LeaseExpiresAt: &lease,
			}, false); err != nil {
				t.Fatalf("nextState=%s error = %v", nextState, err)
			}
			if mapper.lastParams.LeaseExpiresAt != nil {
				t.Fatalf("nextState=%s lease_expires_at = %v, want nil", nextState, mapper.lastParams.LeaseExpiresAt)
			}
		}
	})
}
