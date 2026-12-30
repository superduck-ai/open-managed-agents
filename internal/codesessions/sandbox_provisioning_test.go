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
)

type blockingSandboxProvisioner struct {
	calls    atomic.Int32
	release  chan struct{}
	finished chan error
}

func (p *blockingSandboxProvisioner) EnsureSessionSandbox(ctx context.Context, _ db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	p.calls.Add(1)
	select {
	case <-p.release:
		p.finished <- nil
		return db.EnvironmentSandbox{}, time.Time{}, nil
	case <-ctx.Done():
		p.finished <- ctx.Err()
		return db.EnvironmentSandbox{}, time.Time{}, ctx.Err()
	}
}

func (*blockingSandboxProvisioner) QuiesceSessionSandbox(context.Context, db.CodeSession) error {
	return nil
}

func TestEnsureSessionSandboxReportsProvisioningFailure(t *testing.T) {
	failure := errors.New("provider unavailable")
	handler := &Handler{service: &Service{sandboxProvisioner: failingSandboxProvisioner{failure}}}
	err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "22222222-2222-4222-8222-222222222222"}, false)
	if !errors.Is(err, failure) || !errors.Is(err, errSandboxUnavailable) {
		t.Fatalf("error = %v", err)
	}
}

func TestEnsureSessionSandboxSurvivesCallerCancellation(t *testing.T) {
	provisioner := &blockingSandboxProvisioner{release: make(chan struct{}), finished: make(chan error, 1)}
	handler := &Handler{service: &Service{sandboxProvisioner: provisioner}}
	session := db.CodeSession{UUID: "11111111-1111-4111-8111-111111111111"}

	first, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { firstDone <- handler.ensureSessionSandbox(first, session, false) }()
	for provisioner.calls.Load() == 0 {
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
	if calls := provisioner.calls.Load(); calls != 1 {
		t.Fatalf("provisioning calls = %d, want 1", calls)
	}
}

type recordingExtender struct {
	calls atomic.Int32
}

func (e *recordingExtender) SetTimeout(context.Context, string, time.Duration) error {
	e.calls.Add(1)
	return nil
}

type trackingSandboxProvisioner struct {
	providerID string
	ensures    atomic.Int32
}

func (p *trackingSandboxProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	p.ensures.Add(1)
	id := p.providerID
	return db.EnvironmentSandbox{ProviderSandboxID: &id}, time.Now(), nil
}

func (*trackingSandboxProvisioner) QuiesceSessionSandbox(context.Context, db.CodeSession) error {
	return nil
}

func TestEnsureSessionSandboxAvoidsDuplicateSetTimeout(t *testing.T) {
	provisioner := &trackingSandboxProvisioner{providerID: "sbx_no_dup_renew"}
	extender := &recordingExtender{}
	handler := &Handler{
		service:                &Service{sandboxProvisioner: provisioner},
		sandboxTimeoutExtender: extender,
	}
	handler.cfg.E2B.SandboxTimeout = 20 * time.Second

	session := db.CodeSession{UUID: "33333333-3333-4333-8333-333333333333"}
	if err := handler.ensureSessionSandbox(context.Background(), session, true); err != nil {
		t.Fatalf("ensureSessionSandbox() error = %v", err)
	}
	if extender.calls.Load() != 0 {
		t.Fatalf("duplicate SetTimeout calls = %d, want 0", extender.calls.Load())
	}
	if !handler.sandboxRenewals.fresh("sbx_no_dup_renew", time.Now(), sandboxRenewalWindow(20*time.Second)) {
		t.Fatal("expected local renewal cache to be warmed by ensureSessionSandbox")
	}
}

type failingSandboxProvisioner struct{ err error }

func (p failingSandboxProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return db.EnvironmentSandbox{}, time.Time{}, p.err
}

func (failingSandboxProvisioner) QuiesceSessionSandbox(context.Context, db.CodeSession) error {
	return nil
}

type freshSandboxProvisioner struct {
	sandbox   db.EnvironmentSandbox
	timeoutAt time.Time
}

func (p freshSandboxProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return p.sandbox, p.timeoutAt, nil
}

func (freshSandboxProvisioner) QuiesceSessionSandbox(context.Context, db.CodeSession) error {
	return nil
}

type countingTimeoutExtender struct{ calls atomic.Int32 }

func (e *countingTimeoutExtender) SetTimeout(context.Context, string, time.Duration) error {
	e.calls.Add(1)
	return nil
}

func TestEnsureSessionSandboxWaitersRenewStaleTimeoutOnce(t *testing.T) {
	providerID := "provider-sandbox"
	timeout := 3 * time.Minute
	extender := &countingTimeoutExtender{}
	handler := &Handler{
		service:                &Service{sandboxProvisioner: freshSandboxProvisioner{sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: time.Now().Add(-timeout / 2)}},
		sandboxTimeoutExtender: extender,
	}
	handler.cfg.E2B.SandboxTimeout = timeout
	for range 3 {
		if err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "44444444-4444-4444-8444-444444444444"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if got := extender.calls.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}
}

func TestEnsureSessionSandboxRenewsOnlyWhenProvisionerTimeoutIsStale(t *testing.T) {
	providerID := "provider-sandbox"
	timeout := 3 * time.Minute
	for _, tc := range []struct {
		name      string
		timeoutAt time.Time
		renewals  int32
	}{
		{name: "fresh", timeoutAt: time.Now().Add(-timeout / 6), renewals: 0},
		{name: "stale", timeoutAt: time.Now().Add(-timeout / 2), renewals: 1},
		{name: "unknown", renewals: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extender := &countingTimeoutExtender{}
			handler := &Handler{
				service:                &Service{sandboxProvisioner: freshSandboxProvisioner{sandbox: db.EnvironmentSandbox{ProviderSandboxID: &providerID}, timeoutAt: tc.timeoutAt}},
				sandboxTimeoutExtender: extender,
			}
			handler.cfg.E2B.SandboxTimeout = timeout
			if err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "33333333-3333-4333-8333-333333333333"}, true); err != nil {
				t.Fatal(err)
			}
			if got := extender.calls.Load(); got != tc.renewals {
				t.Fatalf("renewals = %d, want %d", got, tc.renewals)
			}
		})
	}
}

func TestEnsureSessionSandboxSkipsSetTimeoutWhenPersistedLeaseIsFreshAcrossPods(t *testing.T) {
	providerID := "provider-sandbox-shared"
	timeout := 30 * time.Second
	freshLease := time.Now().Add(25 * time.Second)
	extender := &countingTimeoutExtender{}
	handler := &Handler{
		service: &Service{sandboxProvisioner: freshSandboxProvisioner{
			sandbox: db.EnvironmentSandbox{
				ProviderSandboxID: &providerID,
				State:             "running",
				LeaseExpiresAt:    &freshLease,
			},
			timeoutAt: time.Now().Add(-time.Minute),
		}},
		sandboxTimeoutExtender: extender,
	}
	handler.cfg.E2B.SandboxTimeout = timeout
	if err := handler.ensureSessionSandbox(context.Background(), db.CodeSession{UUID: "55555555-5555-4555-8555-555555555555"}, true); err != nil {
		t.Fatal(err)
	}
	if got := extender.calls.Load(); got != 0 {
		t.Fatalf("redundant cross-pod SetTimeout calls = %d, want 0", got)
	}
	if !sandboxLeaseFresh(db.EnvironmentSandbox{State: "running", LeaseExpiresAt: &freshLease}, time.Now(), timeout) {
		t.Fatal("expected persisted running lease with 25s remaining of 30s to be fresh")
	}
	staleLease := time.Now().Add(15 * time.Second)
	if sandboxLeaseFresh(db.EnvironmentSandbox{State: "running", LeaseExpiresAt: &staleLease}, time.Now(), timeout) {
		t.Fatal("expected persisted running lease with 15s remaining of 30s to be stale")
	}
}

func TestRenewStaleSandboxTimeoutWakesPausedSandboxDespiteFreshCache(t *testing.T) {
	providerID := "provider-sandbox-paused"
	timeout := 30 * time.Second
	extender := &countingTimeoutExtender{}
	handler := &Handler{
		sandboxTimeoutExtender: extender,
	}
	handler.cfg.E2B.SandboxTimeout = timeout
	handler.sandboxRenewals.record(providerID, time.Now(), sandboxRenewalWindow(timeout))

	renewed, err := handler.renewStaleSandboxTimeout(context.Background(), db.EnvironmentSandbox{
		ProviderSandboxID: &providerID,
		State:             "paused",
	})
	if err != nil {
		t.Fatalf("renewStaleSandboxTimeout() error = %v", err)
	}
	if !renewed || extender.calls.Load() != 1 {
		t.Fatalf("renewed = %t calls = %d, want true and 1", renewed, extender.calls.Load())
	}
}

type failingLeaseStore struct {
	*db.DB
	err error
}

func (s *failingLeaseStore) TransitionSandboxPhase(_ context.Context, transition db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	if transition.NextPhase != db.SandboxPhaseToolExecuting || !transition.RequireResumable || transition.LeaseExpiresAt == nil {
		return db.SandboxPhaseDelta{}, errors.New("invalid lease transition")
	}
	return db.SandboxPhaseDelta{}, s.err
}

func TestRenewSandboxTimeoutWithPhaseReturnsTransitionErrorWithoutCachingFresh(t *testing.T) {
	providerID := "provider-sandbox-phase-err"
	timeout := 30 * time.Second
	store := &failingLeaseStore{err: errors.New("transition failed")}
	extender := &countingTimeoutExtender{}
	sandbox := db.EnvironmentSandbox{UUID: "sbx-uuid-phase-err", ProviderSandboxID: &providerID, State: "running"}
	var cache sandboxRenewals
	renew := func() error {
		return cache.renew(t.Context(), store, extender, sandbox, timeout, db.SandboxPhaseToolExecuting)
	}
	if err := renew(); !errors.Is(err, store.err) || cache.fresh(providerID, time.Now(), sandboxRenewalWindow(timeout)) {
		t.Fatalf("failed phase write must not cache a lease: %v", err)
	}
	store.err = nil
	if err := renew(); err != nil || !cache.fresh(providerID, time.Now(), sandboxRenewalWindow(timeout)) || extender.calls.Load() != 2 {
		t.Fatalf("expected successful retry: %v", err)
	}
}

func TestToolCallAllowsSandboxRenewalRejectsCompletedAndMismatchedAttempts(t *testing.T) {
	sbx := "sbx-1"
	other := "sbx-2"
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

type barrierLeaseStore struct {
	mu      sync.Mutex
	sandbox db.EnvironmentSandbox
}

func (s *barrierLeaseStore) GetEnvironmentSandboxByUUID(_ context.Context, _, _, _ string) (db.EnvironmentSandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandbox, nil
}

func (s *barrierLeaseStore) TransitionSandboxPhase(_ context.Context, tr db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr.RequireRunning && s.sandbox.State != "running" {
		return db.SandboxPhaseDelta{}, db.ErrSandboxNotRunning
	}
	s.sandbox.State = tr.NextState
	s.sandbox.PhaseState = tr.NextPhase
	s.sandbox.LeaseExpiresAt = tr.LeaseExpiresAt
	return db.SandboxPhaseDelta{}, nil
}

type barrierResumableExtender struct {
	setTimeoutCalls atomic.Int32
	resumeCalls     atomic.Int32
	entered         chan struct{}
	release         chan struct{}
}

func (e *barrierResumableExtender) SetTimeout(context.Context, string, time.Duration) error {
	e.setTimeoutCalls.Add(1)
	close(e.entered)
	<-e.release
	return nil
}

func (e *barrierResumableExtender) ResumeSandbox(context.Context, string, time.Duration) error {
	e.resumeCalls.Add(1)
	return nil
}

func TestLateHeartbeatCannotReverseCompletedPauseWithBarrier(t *testing.T) {
	providerID := "prov_barrier"
	store := &barrierLeaseStore{
		sandbox: db.EnvironmentSandbox{UUID: "sbx-barrier", State: "running", ProviderSandboxID: &providerID},
	}
	extender := &barrierResumableExtender{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var cache sandboxRenewals
	done := make(chan error, 1)
	go func() {
		done <- cache.renewRunning(t.Context(), store, extender, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
	}()

	<-extender.entered
	store.mu.Lock()
	store.sandbox.State = "paused"
	store.sandbox.PhaseState = db.SandboxPhasePaused
	store.sandbox.LeaseExpiresAt = nil
	store.mu.Unlock()
	close(extender.release)

	if err := <-done; !errors.Is(err, db.ErrSandboxNotRunning) {
		t.Fatalf("late heartbeat renewal err = %v, want ErrSandboxNotRunning", err)
	}
	if extender.resumeCalls.Load() != 0 {
		t.Fatalf("ResumeSandbox calls = %d, want 0", extender.resumeCalls.Load())
	}
	if cache.fresh(providerID, time.Now(), sandboxRenewalWindow(30*time.Second)) {
		t.Fatal("failed late heartbeat renewal must not cache fresh lease")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.sandbox.State != "paused" || store.sandbox.PhaseState != db.SandboxPhasePaused {
		t.Fatalf("sandbox state after late heartbeat = %+v, want paused", store.sandbox)
	}
}

type quiesceRecordingProvisioner struct {
	quiesced chan db.CodeSession
}

func (p *quiesceRecordingProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return db.EnvironmentSandbox{}, time.Time{}, nil
}

func (p *quiesceRecordingProvisioner) QuiesceSessionSandbox(_ context.Context, session db.CodeSession) error {
	p.quiesced <- session
	return nil
}

func TestAfterToolCallSubmitQuiescesOnTerminalValidationFailure(t *testing.T) {
	provisioner := &quiesceRecordingProvisioner{quiesced: make(chan db.CodeSession, 1)}
	handler := &Handler{service: &Service{sandboxProvisioner: provisioner}}
	session := db.CodeSession{
		OrganizationUUID: "org-1",
		WorkspaceUUID:    "ws-1",
		ExternalID:       "cse_mem_denied",
		Metadata:         json.RawMessage(`{"config":{"worker_transport":"claim"}}`),
	}
	scope := db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionID: "cse_mem_denied"}
	deniedCall := db.SandboxToolCall{State: "failed"}

	if err := handler.afterToolCallSubmit(t.Context(), scope, &session, deniedCall, nil); err != nil {
		t.Fatalf("afterToolCallSubmit() error = %v", err)
	}
	select {
	case got := <-provisioner.quiesced:
		if got.ExternalID != session.ExternalID {
			t.Fatalf("quiesced session = %q, want %q", got.ExternalID, session.ExternalID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected QuiesceSessionSandbox to be scheduled on terminal validation failure")
	}
}

func TestEnsureSandboxForPendingToolCallWakesExpiredRunningLeaseOnce(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-2 * time.Second)
	fresh := now.Add(25 * time.Second)
	providerID := "prov_pending_wake"
	session := db.CodeSession{
		UUID: "cs-pending-wake", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "cse_pending_wake",
	}
	scope := db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", CodeSessionID: "cse_pending_wake"}

	t.Run("expired running lease wakes sandbox once", func(t *testing.T) {
		provisioner := &trackingSandboxProvisioner{providerID: providerID}
		handler := &Handler{
			service: &Service{sandboxProvisioner: provisioner},
			findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
				return db.EnvironmentSandbox{
					UUID: "sbx-expired", State: "running", ProviderSandboxID: &providerID, LeaseExpiresAt: &expired,
				}, nil
			},
		}
		if err := handler.ensureSandboxForPendingToolCall(t.Context(), scope, &session); err != nil {
			t.Fatalf("ensureSandboxForPendingToolCall() error = %v", err)
		}
		if got := provisioner.ensures.Load(); got != 1 {
			t.Fatalf("EnsureSessionSandbox calls = %d, want 1", got)
		}
	})

	t.Run("unexpired running lease skips wake", func(t *testing.T) {
		provisioner := &trackingSandboxProvisioner{providerID: providerID}
		handler := &Handler{
			service: &Service{sandboxProvisioner: provisioner},
			findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
				return db.EnvironmentSandbox{
					UUID: "sbx-fresh", State: "running", ProviderSandboxID: &providerID, LeaseExpiresAt: &fresh,
				}, nil
			},
		}
		if err := handler.ensureSandboxForPendingToolCall(t.Context(), scope, &session); err != nil {
			t.Fatalf("ensureSandboxForPendingToolCall() error = %v", err)
		}
		if got := provisioner.ensures.Load(); got != 0 {
			t.Fatalf("EnsureSessionSandbox calls = %d, want 0", got)
		}
	})
}

func TestMaintenanceRecoveredFinalizationAndExpiredSweepSettleAndQuiesce(t *testing.T) {
	sandboxUUID := "sbx-maint-1"
	session := db.CodeSession{
		UUID: "cs-maint-uuid", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "cse_maint_1",
		Metadata: json.RawMessage(`{"config":{"worker_transport":"claim"}}`),
	}

	t.Run("recovered finalization resolves session by code_session_uuid", func(t *testing.T) {
		provisioner := &quiesceRecordingProvisioner{quiesced: make(chan db.CodeSession, 1)}
		var settled atomic.Int32
		finalizer := "memory_version"
		handler := &Handler{
			service: &Service{sandboxProvisioner: provisioner},
			loadScopedCodeSessionByUUIDFunc: func(_ context.Context, org, ws, id string) (db.CodeSession, bool, error) {
				if org != "org-1" || ws != "ws-1" || id != "cs-maint-uuid" {
					return db.CodeSession{}, false, nil
				}
				return session, true, nil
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
		call := db.SandboxToolCall{
			UUID: "tc-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
			CodeSessionUUID: "cs-maint-uuid", SandboxUUID: &sandboxUUID,
			State: "finalizing", Finalizer: &finalizer,
			FinalizerState: json.RawMessage(`{"before_id":"ver-1","expected_sha256":"abc","session_id":"ses_1","store_id":"ms_1","memory_path":"note.md"}`),
		}
		handler.finalizeToolCall(t.Context(), call, db.SandboxToolCallScope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}, false)
		if settled.Load() != 1 {
			t.Fatalf("settled calls = %d, want 1", settled.Load())
		}
		select {
		case got := <-provisioner.quiesced:
			if got.ExternalID != session.ExternalID {
				t.Fatalf("quiesced session = %q, want %q", got.ExternalID, session.ExternalID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected recovered finalization to schedule QuiesceSessionSandbox")
		}
	})

	t.Run("expired last call from maintenance sweep settles and quiesces", func(t *testing.T) {
		provisioner := &quiesceRecordingProvisioner{quiesced: make(chan db.CodeSession, 1)}
		var settled atomic.Int32
		handler := &Handler{
			service: &Service{sandboxProvisioner: provisioner},
			loadScopedCodeSessionByUUIDFunc: func(_ context.Context, org, ws, id string) (db.CodeSession, bool, error) {
				if org != "org-1" || ws != "ws-1" || id != "cs-maint-uuid" {
					return db.CodeSession{}, false, nil
				}
				return session, true, nil
			},
			settleSandboxToolExecutionFunc: func(_ context.Context, org, ws, sbx string) (bool, error) {
				if org == "org-1" && ws == "ws-1" && sbx == sandboxUUID {
					settled.Add(1)
				}
				return true, nil
			},
		}
		handler.handleSweptToolCalls(t.Context(), []db.SandboxToolCall{
			{
				UUID: "tc-expired", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
				CodeSessionUUID: "cs-maint-uuid", SandboxUUID: &sandboxUUID, State: "expired",
			},
		})
		if settled.Load() != 1 {
			t.Fatalf("settled calls = %d, want 1", settled.Load())
		}
		select {
		case got := <-provisioner.quiesced:
			if got.ExternalID != session.ExternalID {
				t.Fatalf("quiesced session = %q, want %q", got.ExternalID, session.ExternalID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected swept expired call to schedule QuiesceSessionSandbox")
		}
	})
}

func TestAfterToolCallEventTerminalHeartbeatSettlesAndQuiescesWithoutProviderRenewal(t *testing.T) {
	sandboxUUID := "sbx-hb-terminal"
	providerID := "prov-hb-terminal"
	session := db.CodeSession{
		UUID: "cs-hb-terminal", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "cse_hb_terminal",
		Metadata: json.RawMessage(`{"config":{"worker_transport":"claim"}}`),
	}
	scope := db.SandboxToolCallScope{
		OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
		CodeSessionID: session.ExternalID, SandboxUUID: sandboxUUID,
	}

	t.Run("heartbeat committing terminal lost state settles, quiesces, and skips provider renewal", func(t *testing.T) {
		provisioner := &quiesceRecordingProvisioner{quiesced: make(chan db.CodeSession, 1)}
		extender := &countingTimeoutExtender{}
		var settled atomic.Int32
		handler := &Handler{
			service:                &Service{sandboxProvisioner: provisioner},
			sandboxTimeoutExtender: extender,
			findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
				return db.EnvironmentSandbox{
					UUID: sandboxUUID, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
					State: "running", ProviderSandboxID: &providerID,
				}, nil
			},
			loadScopedCodeSessionFunc: func(_ context.Context, org, ws, extID string) (db.CodeSession, bool, error) {
				if org == "org-1" && ws == "ws-1" && extID == session.ExternalID {
					return session, true, nil
				}
				return db.CodeSession{}, false, nil
			},
			settleSandboxToolExecutionFunc: func(_ context.Context, org, ws, sbx string) (bool, error) {
				if org == "org-1" && ws == "ws-1" && sbx == sandboxUUID {
					settled.Add(1)
				}
				return true, nil
			},
		}
		handler.cfg.E2B.SandboxTimeout = 30 * time.Second

		call := db.SandboxToolCall{
			UUID: "tc-hb-lost", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
			CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID,
			Attempt: 1, State: "lost",
		}
		handler.afterToolCallEvent(t.Context(), scope, "heartbeat", 1, call)

		if got := settled.Load(); got != 1 {
			t.Fatalf("settled calls = %d, want 1", got)
		}
		if got := extender.calls.Load(); got != 0 {
			t.Fatalf("SetTimeout calls = %d, want 0", got)
		}
		select {
		case got := <-provisioner.quiesced:
			if got.ExternalID != session.ExternalID {
				t.Fatalf("quiesced session = %q, want %q", got.ExternalID, session.ExternalID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected terminal heartbeat to schedule QuiesceSessionSandbox")
		}
	})

	t.Run("live running heartbeat on same handler renews provider without settling or quiescing", func(t *testing.T) {
		provisioner := &quiesceRecordingProvisioner{quiesced: make(chan db.CodeSession, 1)}
		extender := &countingTimeoutExtender{}
		var settled atomic.Int32
		handler := &Handler{
			service:                &Service{sandboxProvisioner: provisioner},
			sandboxTimeoutExtender: extender,
			findResumableSandboxFunc: func(context.Context, string) (db.EnvironmentSandbox, error) {
				return db.EnvironmentSandbox{
					UUID: sandboxUUID, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
					State: "running", ProviderSandboxID: &providerID,
				}, nil
			},
			loadScopedCodeSessionFunc: func(context.Context, string, string, string) (db.CodeSession, bool, error) {
				return session, true, nil
			},
			settleSandboxToolExecutionFunc: func(context.Context, string, string, string) (bool, error) {
				settled.Add(1)
				return true, nil
			},
		}
		handler.cfg.E2B.SandboxTimeout = 30 * time.Second

		call := db.SandboxToolCall{
			UUID: "tc-hb-live", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1",
			CodeSessionUUID: session.UUID, SandboxUUID: &sandboxUUID,
			Attempt: 1, State: "running",
		}
		handler.afterToolCallEvent(t.Context(), scope, "heartbeat", 1, call)

		if got := extender.calls.Load(); got != 1 {
			t.Fatalf("SetTimeout calls = %d, want 1", got)
		}
		if got := settled.Load(); got != 0 {
			t.Fatalf("settled calls = %d, want 0", got)
		}
		select {
		case got := <-provisioner.quiesced:
			t.Fatalf("unexpected quiesce for live heartbeat: %q", got.ExternalID)
		default:
		}
	})
}
