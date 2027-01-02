package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

type stubSandboxProvisioner struct {
	ensures   atomic.Int32
	sandbox   db.EnvironmentSandbox
	timeoutAt time.Time
	err       error
	release   chan struct{}
	finished  chan error
	quiesced  chan db.CodeSession
}

func (p *stubSandboxProvisioner) EnsureSessionSandbox(ctx context.Context, _ db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	p.ensures.Add(1)
	if p.release != nil {
		select {
		case <-p.release:
			p.finished <- p.err
			return p.sandbox, p.timeoutAt, p.err
		case <-ctx.Done():
			p.finished <- ctx.Err()
			return db.EnvironmentSandbox{}, time.Time{}, ctx.Err()
		}
	}
	return p.sandbox, p.timeoutAt, p.err
}

func (p *stubSandboxProvisioner) QuiesceSessionSandbox(_ context.Context, session db.CodeSession) error {
	if p.quiesced != nil {
		p.quiesced <- session
	}
	return nil
}

type countingTimeoutExtender struct {
	calls       atomic.Int32
	resumeCalls atomic.Int32
	entered     chan struct{}
	release     chan struct{}
}

func (e *countingTimeoutExtender) SetTimeout(context.Context, string, time.Duration) error {
	e.calls.Add(1)
	if e.entered != nil {
		close(e.entered)
		<-e.release
	}
	return nil
}

func (e *countingTimeoutExtender) ResumeSandbox(context.Context, string, time.Duration) error {
	e.resumeCalls.Add(1)
	return nil
}

func assertQuiescedSession(t *testing.T, ch <-chan db.CodeSession, wantExternalID string) {
	t.Helper()
	select {
	case got := <-ch:
		if got.ExternalID != wantExternalID {
			t.Fatalf("quiesced session = %q, want %q", got.ExternalID, wantExternalID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for QuiesceSessionSandbox(%q)", wantExternalID)
	}
}

func TestEnsureSessionSandboxReportsProvisioningFailure(t *testing.T) {
	failure := errors.New("provider unavailable")
	handler := &Handler{service: &Service{sandboxProvisioner: &stubSandboxProvisioner{err: failure}}}
	err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "22222222-2222-4222-8222-222222222222"}, false)
	if !errors.Is(err, failure) || !errors.Is(err, errSandboxUnavailable) {
		t.Fatalf("error = %v", err)
	}
}

func TestEnsureSessionSandboxSurvivesCallerCancellation(t *testing.T) {
	provisioner := &stubSandboxProvisioner{release: make(chan struct{}), finished: make(chan error, 1)}
	handler := &Handler{service: &Service{sandboxProvisioner: provisioner}}
	session := db.CodeSession{UUID: "11111111-1111-4111-8111-111111111111"}

	first, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- handler.ensureSessionSandbox(first, session, false) }()
	for provisioner.ensures.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-firstDone; !errors.Is(err, context.Canceled) || !errors.Is(err, errSandboxUnavailable) {
		t.Fatalf("cancelled caller error = %v", err)
	}
	select {
	case err := <-provisioner.finished:
		t.Fatalf("provisioning stopped with the caller: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	retry := make(chan error, 1)
	go func() { retry <- handler.ensureSessionSandbox(context.Background(), session, false) }()
	time.Sleep(20 * time.Millisecond)
	close(provisioner.release)
	if err := <-retry; err != nil {
		t.Fatalf("retry error = %v", err)
	}
	if err := <-provisioner.finished; err != nil {
		t.Fatalf("provisioning error = %v", err)
	}
	if calls := provisioner.ensures.Load(); calls != 1 {
		t.Fatalf("provisioning calls = %d, want 1", calls)
	}
}

func TestEnsureSessionSandboxRenewalCachingAndFreshness(t *testing.T) {
	providerID := "provider-sandbox"
	timeout := 3 * time.Minute
	freshLease := time.Now().Add(25 * time.Second)

	for _, tc := range []struct {
		name      string
		timeout   time.Duration
		sandbox   db.EnvironmentSandbox
		timeoutAt time.Time
		repeat    int
		wantCalls int32
	}{
		{name: "fresh_provisioner_warms_cache", timeout: 20 * time.Second, sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: time.Now(), repeat: 1, wantCalls: 0},
		{name: "fresh_within_window", timeout: timeout, sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: time.Now().Add(-timeout / 6), repeat: 1, wantCalls: 0},
		{name: "stale_renews_once_across_waiters", timeout: timeout, sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: time.Now().Add(-timeout / 2), repeat: 3, wantCalls: 1},
		{name: "unknown_timeout_renews", timeout: timeout, sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, repeat: 1, wantCalls: 1},
		{name: "fresh_persisted_lease_skips_cross_pod_rpc", timeout: 30 * time.Second, sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID, State: "running", LeaseExpiresAt: &freshLease}, timeoutAt: time.Now().Add(-time.Minute), repeat: 1, wantCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extender := &countingTimeoutExtender{}
			handler := &Handler{
				service:                &Service{sandboxProvisioner: &stubSandboxProvisioner{sandbox: tc.sandbox, timeoutAt: tc.timeoutAt}},
				sandboxTimeoutExtender: extender,
			}
			handler.cfg.E2B.SandboxTimeout = tc.timeout
			for range tc.repeat {
				if err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "33333333-3333-4333-8333-333333333333"}, true); err != nil {
					t.Fatal(err)
				}
			}
			if got := extender.calls.Load(); got != tc.wantCalls {
				t.Fatalf("renewals = %d, want %d", got, tc.wantCalls)
			}
			if tc.name == "fresh_provisioner_warms_cache" && !handler.sandboxRenewals.fresh(providerID, time.Now(), sandboxRenewalWindow(tc.timeout)) {
				t.Fatal("expected local renewal cache to be warmed")
			}
		})
	}

	t.Run("wakes_paused_sandbox_despite_fresh_cache", func(t *testing.T) {
		extender := &countingTimeoutExtender{}
		handler := &Handler{sandboxTimeoutExtender: extender}
		handler.cfg.E2B.SandboxTimeout = 30 * time.Second
		handler.sandboxRenewals.record(providerID, time.Now(), sandboxRenewalWindow(30*time.Second))
		renewed, err := handler.renewStaleSandboxTimeout(context.Background(), db.EnvironmentSandbox{ProviderSandboxID: &providerID, State: "paused"})
		if err != nil || !renewed || extender.resumeCalls.Load() != 1 || extender.calls.Load() != 0 {
			t.Fatalf("renewed=%t resume=%d setTimeout=%d err=%v, want true/1/0/nil", renewed, extender.resumeCalls.Load(), extender.calls.Load(), err)
		}
	})

	if _, ok := sandboxruntime.FreshRunningLease(db.EnvironmentSandbox{State: "running", LeaseExpiresAt: &freshLease}, time.Now(), 30*time.Second); !ok {
		t.Fatal("expected 25s remaining of 30s to be fresh")
	}
	staleLease := time.Now().Add(15 * time.Second)
	if _, ok := sandboxruntime.FreshRunningLease(db.EnvironmentSandbox{State: "running", LeaseExpiresAt: &staleLease}, time.Now(), 30*time.Second); ok {
		t.Fatal("expected 15s remaining of 30s to be stale")
	}
}

type stubLeaseStore struct {
	mu      sync.Mutex
	sandbox db.EnvironmentSandbox
	err     error
}

func (s *stubLeaseStore) GetEnvironmentSandboxByUUID(context.Context, string, string, string) (db.EnvironmentSandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandbox, nil
}

func (s *stubLeaseStore) TransitionSandboxPhase(_ context.Context, tr db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return db.SandboxPhaseDelta{}, s.err
	}
	if tr.RequireRunning && s.sandbox.State != "running" {
		return db.SandboxPhaseDelta{}, db.ErrSandboxNotRunning
	}
	s.sandbox.State, s.sandbox.PhaseState, s.sandbox.LeaseExpiresAt = tr.NextState, tr.NextPhase, tr.LeaseExpiresAt
	return db.SandboxPhaseDelta{}, nil
}

func TestRenewSandboxTimeoutWithPhaseAndLateHeartbeatBarrier(t *testing.T) {
	providerID := "provider-sandbox-phase"
	timeout := 30 * time.Second

	t.Run("transition_error_does_not_cache_fresh", func(t *testing.T) {
		store := &stubLeaseStore{err: errors.New("transition failed")}
		extender := &countingTimeoutExtender{}
		sandbox := db.EnvironmentSandbox{UUID: "sbx-phase-err", ProviderSandboxID: &providerID, State: "running"}
		var cache sandboxRenewals
		if err := cache.renew(t.Context(), store, extender, sandbox, timeout, db.SandboxPhaseToolExecuting); !errors.Is(err, store.err) || cache.fresh(providerID, time.Now(), sandboxRenewalWindow(timeout)) {
			t.Fatalf("failed phase write must not cache lease: %v", err)
		}
		store.err = nil
		if err := cache.renew(t.Context(), store, extender, sandbox, timeout, db.SandboxPhaseToolExecuting); err != nil || !cache.fresh(providerID, time.Now(), sandboxRenewalWindow(timeout)) || extender.calls.Load() != 2 {
			t.Fatalf("expected successful retry: %v", err)
		}
	})

	t.Run("late_heartbeat_cannot_reverse_completed_pause", func(t *testing.T) {
		store := &stubLeaseStore{sandbox: db.EnvironmentSandbox{UUID: "sbx-barrier", State: "running", ProviderSandboxID: &providerID}}
		extender := &countingTimeoutExtender{entered: make(chan struct{}), release: make(chan struct{})}
		var cache sandboxRenewals
		done := make(chan error, 1)
		go func() {
			done <- cache.renewRunning(t.Context(), store, extender, store.sandbox, timeout, db.SandboxPhaseToolExecuting)
		}()
		<-extender.entered
		store.mu.Lock()
		store.sandbox.State, store.sandbox.PhaseState, store.sandbox.LeaseExpiresAt = "paused", db.SandboxPhasePaused, nil
		store.mu.Unlock()
		close(extender.release)

		if err := <-done; !errors.Is(err, db.ErrSandboxNotRunning) || extender.resumeCalls.Load() != 0 || cache.fresh(providerID, time.Now(), sandboxRenewalWindow(timeout)) {
			t.Fatalf("late heartbeat broke pause barrier: resumeCalls=%d", extender.resumeCalls.Load())
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.sandbox.State != "paused" || store.sandbox.PhaseState != db.SandboxPhasePaused {
			t.Fatalf("sandbox = %+v, want paused", store.sandbox)
		}
	})
}

func TestToolCallAllowsSandboxRenewalRejectsCompletedAndMismatchedAttempts(t *testing.T) {
	sbx, other := "sbx-1", "sbx-2"
	for _, tc := range []struct {
		name    string
		event   string
		attempt int
		call    db.SandboxToolCall
		want    bool
	}{
		{"live running started", "started", 1, db.SandboxToolCall{State: "running", Attempt: 1, SandboxUUID: &sbx}, true},
		{"live running heartbeat", "heartbeat", 2, db.SandboxToolCall{State: "running", Attempt: 2, SandboxUUID: &sbx}, true},
		{"cancel requested heartbeat", "heartbeat", 1, db.SandboxToolCall{State: "cancel_requested", Attempt: 1, SandboxUUID: &sbx}, true},
		{"completed succeeded", "heartbeat", 1, db.SandboxToolCall{State: "succeeded", Attempt: 1, SandboxUUID: &sbx}, false},
		{"completed failed", "started", 1, db.SandboxToolCall{State: "failed", Attempt: 1, SandboxUUID: &sbx}, false},
		{"completed cancelled", "heartbeat", 1, db.SandboxToolCall{State: "cancelled", Attempt: 1, SandboxUUID: &sbx}, false},
		{"finalizing", "heartbeat", 1, db.SandboxToolCall{State: "finalizing", Attempt: 1, SandboxUUID: &sbx}, false},
		{"wrong attempt", "heartbeat", 1, db.SandboxToolCall{State: "running", Attempt: 2, SandboxUUID: &sbx}, false},
		{"wrong sandbox", "heartbeat", 1, db.SandboxToolCall{State: "running", Attempt: 1, SandboxUUID: &other}, false},
		{"reject event", "reject", 1, db.SandboxToolCall{State: "running", Attempt: 1, SandboxUUID: &sbx}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := toolCallAllowsSandboxRenewal(tc.event, tc.attempt, sbx, tc.call); got != tc.want {
				t.Fatalf("toolCallAllowsSandboxRenewal() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestAfterToolCallSubmitAndPendingWake(t *testing.T) {
	now := time.Now().UTC()
	expired, fresh := now.Add(-2*time.Second), now.Add(25*time.Second)
	providerID := "prov_pending_wake"
	session := db.CodeSession{
		UUID: "cs-pending-wake", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
		ExternalID: "cse_pending_wake", Metadata: json.RawMessage(`{"config":{"worker_transport":"claim"}}`),
	}
	scope := db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionID: session.ExternalID}

	t.Run("terminal_validation_failure_quiesces", func(t *testing.T) {
		provisioner := &stubSandboxProvisioner{quiesced: make(chan db.CodeSession, 1)}
		handler := &Handler{service: &Service{sandboxProvisioner: provisioner}}
		if err := handler.afterToolCallSubmit(t.Context(), scope, &session, db.SandboxToolCall{State: "failed"}, nil); err != nil {
			t.Fatal(err)
		}
		assertQuiescedSession(t, provisioner.quiesced, session.ExternalID)
	})

	for _, tc := range []struct {
		name        string
		lease       *time.Time
		loaded      *db.CodeSession
		wantEnsures int32
	}{
		{"expired_running_lease_wakes_once", &expired, &session, 1},
		{"expired_running_lease_loads_session_via_hook", &expired, nil, 1},
		{"unexpired_running_lease_skips_wake", &fresh, &session, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provisioner := &stubSandboxProvisioner{sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: now}
			handler := &Handler{
				service: &Service{sandboxProvisioner: provisioner},
				findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
					return db.EnvironmentSandbox{UUID: "sbx-1", State: "running", ProviderSandboxID: &providerID, LeaseExpiresAt: tc.lease}, nil
				},
				loadScopedCodeSessionFunc: func(context.Context, string, string, string) (db.CodeSession, bool, error) {
					return session, true, nil
				},
			}
			if err := handler.ensureSandboxForPendingToolCall(t.Context(), scope, tc.loaded); err != nil {
				t.Fatal(err)
			}
			if got := provisioner.ensures.Load(); got != tc.wantEnsures {
				t.Fatalf("EnsureSessionSandbox calls = %d, want %d", got, tc.wantEnsures)
			}
		})
	}
}

func TestTerminalToolCallPathsSettleAndQuiesce(t *testing.T) {
	sandboxUUID, providerID := "sbx-term-1", "prov-term-1"
	session := db.CodeSession{
		UUID: "cs-term-uuid", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "cse_term_1",
		Metadata: json.RawMessage(`{"config":{"worker_transport":"claim"}}`),
	}
	newHandler := func() (*Handler, *stubSandboxProvisioner, *countingTimeoutExtender, *atomic.Int32) {
		provisioner := &stubSandboxProvisioner{quiesced: make(chan db.CodeSession, 1)}
		extender := &countingTimeoutExtender{}
		var settled atomic.Int32
		h := &Handler{
			service:                &Service{sandboxProvisioner: provisioner},
			sandboxTimeoutExtender: extender,
			findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
				return db.EnvironmentSandbox{UUID: sandboxUUID, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", State: "running", ProviderSandboxID: &providerID}, nil
			},
			loadScopedCodeSessionByUUIDFunc: func(_ context.Context, org, ws, id string) (db.CodeSession, bool, error) {
				return session, org == "org-1" && ws == "ws-1" && id == session.UUID, nil
			},
			loadScopedCodeSessionFunc: func(_ context.Context, org, ws, extID string) (db.CodeSession, bool, error) {
				return session, org == "org-1" && ws == "ws-1" && extID == session.ExternalID, nil
			},
			settleSandboxToolExecutionFunc: func(_ context.Context, org, ws, sbx string) (bool, error) {
				if org == "org-1" && ws == "ws-1" && sbx == sandboxUUID {
					settled.Add(1)
				}
				return true, nil
			},
			finalizeSandboxToolCallFunc: func(_ context.Context, call db.SandboxToolCall, _ []byte) (db.SandboxToolCall, error) {
				call.State = "succeeded"
				return call, nil
			},
			loadMemoryToolVersion: func(context.Context, db.CodeSession, string, string) (memoryToolVersion, error) {
				return memoryToolVersion{ID: "ver-2", SessionID: "ses_1", SHA256: "abc"}, nil
			},
		}
		h.cfg.E2B.SandboxTimeout = 30 * time.Second
		return h, provisioner, extender, &settled
	}

	t.Run("recovered_finalization", func(t *testing.T) {
		h, prov, _, settled := newHandler()
		fin := "memory_version"
		h.finalizeToolCall(t.Context(), db.SandboxToolCall{
			UUID: "tc-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID,
			State: "finalizing", Finalizer: &fin,
			FinalizerState: json.RawMessage(`{"before_id":"ver-1","expected_sha256":"abc","session_id":"ses_1","store_id":"ms_1","memory_path":"note.md"}`),
		}, db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}, false)
		if settled.Load() != 1 {
			t.Fatalf("settled = %d, want 1", settled.Load())
		}
		assertQuiescedSession(t, prov.quiesced, session.ExternalID)
	})

	t.Run("expired_maintenance_sweep", func(t *testing.T) {
		h, prov, _, settled := newHandler()
		h.handleSweptToolCalls(t.Context(), []db.SandboxToolCall{{
			UUID: "tc-expired", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID, State: "expired",
		}})
		if settled.Load() != 1 {
			t.Fatalf("settled = %d, want 1", settled.Load())
		}
		assertQuiescedSession(t, prov.quiesced, session.ExternalID)
	})

	scope := db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionID: session.ExternalID, SandboxUUID: sandboxUUID}
	t.Run("terminal_heartbeat_settles_and_skips_renewal", func(t *testing.T) {
		h, prov, ext, settled := newHandler()
		h.afterToolCallEvent(t.Context(), scope, "heartbeat", 1, db.SandboxToolCall{
			UUID: "tc-lost", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID, Attempt: 1, State: "lost",
		})
		if settled.Load() != 1 || ext.calls.Load() != 0 {
			t.Fatalf("settled=%d setTimeout=%d, want 1/0", settled.Load(), ext.calls.Load())
		}
		assertQuiescedSession(t, prov.quiesced, session.ExternalID)
	})

	t.Run("live_heartbeat_renews_without_quiescing", func(t *testing.T) {
		h, prov, ext, settled := newHandler()
		h.afterToolCallEvent(t.Context(), scope, "heartbeat", 1, db.SandboxToolCall{
			UUID: "tc-live", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID, Attempt: 1, State: "running",
		})
		if ext.calls.Load() != 1 || settled.Load() != 0 {
			t.Fatalf("setTimeout=%d settled=%d, want 1/0", ext.calls.Load(), settled.Load())
		}
		select {
		case got := <-prov.quiesced:
			t.Fatalf("unexpected quiesce: %q", got.ExternalID)
		default:
		}
	})
}
