package sandboxruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeLeaseStore struct {
	mu              sync.Mutex
	sandbox         db.EnvironmentSandbox
	onGet           func()
	getCalls        atomic.Int32
	transitionCalls atomic.Int32
}

func (s *fakeLeaseStore) GetEnvironmentSandboxByUUID(context.Context, string, string, string) (db.EnvironmentSandbox, error) {
	s.getCalls.Add(1)
	if s.onGet != nil {
		s.onGet()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sandbox, nil
}

func (s *fakeLeaseStore) TransitionSandboxPhase(_ context.Context, tr db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error) {
	s.transitionCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if tr.RequireRunning && s.sandbox.State != "running" {
		return db.SandboxPhaseDelta{}, db.ErrSandboxNotRunning
	}
	if tr.RequireResumable {
		switch s.sandbox.State {
		case "paused":
			if s.sandbox.PausePending || !s.sandbox.PhaseStartedAt.Equal(tr.ExpectedPauseAt) {
				return db.SandboxPhaseDelta{}, db.ErrSandboxPauseChanged
			}
		case "running":
		default:
			return db.SandboxPhaseDelta{}, db.ErrSandboxNotRunning
		}
	}
	if tr.LeaseExpiresAt != nil && !(s.sandbox.State == "running" && tr.NextState == "running" && s.sandbox.LeaseExpiresAt != nil && s.sandbox.LeaseExpiresAt.After(*tr.LeaseExpiresAt)) {
		exp := *tr.LeaseExpiresAt
		s.sandbox.LeaseExpiresAt = &exp
	}
	if tr.NextState != "" {
		s.sandbox.State = tr.NextState
	}
	if tr.NextPhase != "" {
		s.sandbox.PhaseState = tr.NextPhase
	}
	return db.SandboxPhaseDelta{}, nil
}

type fakeResumableProvider struct {
	setTimeoutCalls atomic.Int32
	resumeCalls     atomic.Int32
	onSetTimeout    func()
}

func (p *fakeResumableProvider) SetTimeout(context.Context, string, time.Duration) error {
	p.setTimeoutCalls.Add(1)
	if p.onSetTimeout != nil {
		p.onSetTimeout()
	}
	return nil
}

func (p *fakeResumableProvider) ResumeSandbox(context.Context, string, time.Duration) error {
	p.resumeCalls.Add(1)
	return nil
}

func TestRenewLeaseRunningPausedWaitAndRetry(t *testing.T) {
	providerID := "prov_1"
	pauseAt := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)

	t.Run("missing_provider_id_returns_not_running", func(t *testing.T) {
		if _, err := RenewLease(t.Context(), &fakeLeaseStore{}, &fakeResumableProvider{}, db.EnvironmentSandbox{State: "running"}, 30*time.Second, db.SandboxPhaseIdleRunning); !errors.Is(err, db.ErrSandboxNotRunning) {
			t.Fatalf("err = %v, want ErrSandboxNotRunning", err)
		}
	})

	for _, tc := range []struct {
		name            string
		stored, arg     db.EnvironmentSandbox
		phase           string
		clearPendingOn2 bool
		wantSet, wantRe int32
	}{
		{
			name:    "running_calls_SetTimeout",
			stored:  db.EnvironmentSandbox{UUID: "sbx-1", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID},
			phase:   db.SandboxPhaseIdleRunning,
			wantSet: 1,
		},
		{
			name:            "paused_pending_waits_then_resumes",
			stored:          db.EnvironmentSandbox{UUID: "sbx-2", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "paused", PausePending: true, PhaseStartedAt: pauseAt, ProviderSandboxID: &providerID},
			phase:           db.SandboxPhasePortServing,
			clearPendingOn2: true,
			wantRe:          1,
		},
		{
			name:    "pause_changed_retries_and_resumes",
			stored:  db.EnvironmentSandbox{UUID: "sbx-3", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "paused", PhaseStartedAt: pauseAt, ProviderSandboxID: &providerID},
			arg:     db.EnvironmentSandbox{UUID: "sbx-3", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID},
			phase:   db.SandboxPhaseIdleRunning,
			wantSet: 1, wantRe: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeLeaseStore{sandbox: tc.stored}
			if tc.clearPendingOn2 {
				store.onGet = func() {
					if store.getCalls.Load() >= 2 {
						store.mu.Lock()
						store.sandbox.PausePending = false
						store.mu.Unlock()
					}
				}
			}
			arg := tc.arg
			if arg.UUID == "" {
				arg = tc.stored
			}
			provider := &fakeResumableProvider{}
			if started, err := RenewLease(t.Context(), store, provider, arg, 30*time.Second, tc.phase); err != nil || started.IsZero() {
				t.Fatalf("RenewLease() = (%v, %v)", started, err)
			}
			if provider.setTimeoutCalls.Load() != tc.wantSet || provider.resumeCalls.Load() != tc.wantRe {
				t.Fatalf("setTimeout=%d resume=%d, want %d/%d", provider.setTimeoutCalls.Load(), provider.resumeCalls.Load(), tc.wantSet, tc.wantRe)
			}
			if store.sandbox.State != "running" || store.sandbox.PhaseState != tc.phase || store.sandbox.LeaseExpiresAt == nil {
				t.Fatalf("sandbox = %+v", store.sandbox)
			}
		})
	}
}

func TestRenewRunningLeaseAndOutOfOrderExpiry(t *testing.T) {
	providerID := "prov_hb"

	t.Run("rejects_paused_without_provider_calls", func(t *testing.T) {
		store := &fakeLeaseStore{sandbox: db.EnvironmentSandbox{UUID: "sbx-paused", State: "paused", ProviderSandboxID: &providerID}}
		provider := &fakeResumableProvider{}
		if _, err := RenewRunningLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting); !errors.Is(err, db.ErrSandboxNotRunning) {
			t.Fatalf("err = %v, want ErrSandboxNotRunning", err)
		}
		if provider.setTimeoutCalls.Load() != 0 || provider.resumeCalls.Load() != 0 || store.transitionCalls.Load() != 0 {
			t.Fatalf("unexpected calls: set=%d resume=%d tx=%d", provider.setTimeoutCalls.Load(), provider.resumeCalls.Load(), store.transitionCalls.Load())
		}
	})

	t.Run("concurrent_pause_before_commit_is_never_reversed", func(t *testing.T) {
		store := &fakeLeaseStore{sandbox: db.EnvironmentSandbox{UUID: "sbx-race", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID}}
		entered, release := make(chan struct{}), make(chan struct{})
		provider := &fakeResumableProvider{onSetTimeout: func() { close(entered); <-release }}
		done := make(chan error, 1)
		go func() {
			_, err := RenewRunningLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
			done <- err
		}()
		<-entered
		store.mu.Lock()
		store.sandbox.State, store.sandbox.PhaseState, store.sandbox.LeaseExpiresAt = "paused", db.SandboxPhasePaused, nil
		store.mu.Unlock()
		close(release)

		if err := <-done; !errors.Is(err, db.ErrSandboxNotRunning) || provider.resumeCalls.Load() != 0 {
			t.Fatalf("err=%v resumeCalls=%d", err, provider.resumeCalls.Load())
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.sandbox.State != "paused" || store.sandbox.PhaseState != db.SandboxPhasePaused || store.sandbox.LeaseExpiresAt != nil {
			t.Fatalf("pause reversed: %+v", store.sandbox)
		}
	})

	t.Run("out_of_order_completion_preserves_later_expiry", func(t *testing.T) {
		store := &fakeLeaseStore{sandbox: db.EnvironmentSandbox{UUID: "sbx-ooo", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID}}
		started, release := make(chan struct{}), make(chan struct{})
		podADone := make(chan error, 1)
		go func() {
			_, err := RenewRunningLease(t.Context(), store, &fakeResumableProvider{onSetTimeout: func() { close(started); <-release }}, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
			podADone <- err
		}()
		<-started
		time.Sleep(25 * time.Millisecond)

		podBStarted, err := RenewRunningLease(t.Context(), store, &fakeResumableProvider{}, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
		if err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-podADone; err != nil {
			t.Fatal(err)
		}
		store.mu.Lock()
		gotExpiry := store.sandbox.LeaseExpiresAt
		store.mu.Unlock()
		if want := podBStarted.UTC().Add(30 * time.Second); gotExpiry == nil || gotExpiry.Before(want) {
			t.Fatalf("lease_expires_at = %v, want >= %v", gotExpiry, want)
		}
	})
}
