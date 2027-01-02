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
	transitions     []db.SandboxPhaseTransition
	transitionErrs  []error
	onTransition    func(db.SandboxPhaseTransition)
	onGet           func()
	getCalls        atomic.Int32
	transitionCalls atomic.Int32
}

func (s *fakeLeaseStore) GetEnvironmentSandboxByUUID(_ context.Context, _, _, _ string) (db.EnvironmentSandbox, error) {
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
	if s.onTransition != nil {
		s.onTransition(tr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transitions = append(s.transitions, tr)
	if len(s.transitionErrs) > 0 {
		err := s.transitionErrs[0]
		s.transitionErrs = s.transitionErrs[1:]
		if err != nil {
			return db.SandboxPhaseDelta{}, err
		}
	}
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
	if tr.LeaseExpiresAt != nil {
		if s.sandbox.State == "running" && tr.NextState == "running" && s.sandbox.LeaseExpiresAt != nil && s.sandbox.LeaseExpiresAt.After(*tr.LeaseExpiresAt) {
		} else {
			exp := *tr.LeaseExpiresAt
			s.sandbox.LeaseExpiresAt = &exp
		}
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
	onResume        func()
	setTimeoutErr   error
	resumeErr       error
}

func (p *fakeResumableProvider) SetTimeout(_ context.Context, _ string, _ time.Duration) error {
	p.setTimeoutCalls.Add(1)
	if p.onSetTimeout != nil {
		p.onSetTimeout()
	}
	return p.setTimeoutErr
}

func (p *fakeResumableProvider) ResumeSandbox(_ context.Context, _ string, _ time.Duration) error {
	p.resumeCalls.Add(1)
	if p.onResume != nil {
		p.onResume()
	}
	return p.resumeErr
}

func TestRenewLeaseRunningPausedWaitAndRetry(t *testing.T) {
	providerID := "prov_1"
	pauseAt := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)

	t.Run("missing provider id returns not running", func(t *testing.T) {
		_, err := RenewLease(t.Context(), &fakeLeaseStore{}, &fakeResumableProvider{}, db.EnvironmentSandbox{State: "running"}, 30*time.Second, db.SandboxPhaseIdleRunning)
		if !errors.Is(err, db.ErrSandboxNotRunning) {
			t.Fatalf("err = %v, want ErrSandboxNotRunning", err)
		}
	})

	t.Run("running sandbox calls SetTimeout and updates phase", func(t *testing.T) {
		store := &fakeLeaseStore{
			sandbox: db.EnvironmentSandbox{UUID: "sbx-1", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID},
		}
		provider := &fakeResumableProvider{}
		started, err := RenewLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhaseIdleRunning)
		if err != nil || started.IsZero() {
			t.Fatalf("RenewLease() = (%v, %v)", started, err)
		}
		if provider.setTimeoutCalls.Load() != 1 || provider.resumeCalls.Load() != 0 {
			t.Fatalf("calls setTimeout=%d resume=%d, want 1/0", provider.setTimeoutCalls.Load(), provider.resumeCalls.Load())
		}
		if store.sandbox.State != "running" || store.sandbox.PhaseState != db.SandboxPhaseIdleRunning || store.sandbox.LeaseExpiresAt == nil {
			t.Fatalf("sandbox after renew = %+v", store.sandbox)
		}
	})

	t.Run("paused pending sandbox waits until pause settles then resumes", func(t *testing.T) {
		store := &fakeLeaseStore{
			sandbox: db.EnvironmentSandbox{
				UUID: "sbx-2", OrganizationUUID: "org", WorkspaceUUID: "ws",
				State: "paused", PausePending: true, PhaseStartedAt: pauseAt, ProviderSandboxID: &providerID,
			},
		}
		store.onGet = func() {
			if store.getCalls.Load() >= 2 {
				store.mu.Lock()
				store.sandbox.PausePending = false
				store.mu.Unlock()
			}
		}
		provider := &fakeResumableProvider{}
		_, err := RenewLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhasePortServing)
		if err != nil {
			t.Fatalf("RenewLease() error = %v", err)
		}
		if provider.resumeCalls.Load() != 1 || provider.setTimeoutCalls.Load() != 0 {
			t.Fatalf("calls resume=%d setTimeout=%d, want 1/0", provider.resumeCalls.Load(), provider.setTimeoutCalls.Load())
		}
		if store.sandbox.State != "running" || store.sandbox.PhaseState != db.SandboxPhasePortServing {
			t.Fatalf("sandbox = %+v", store.sandbox)
		}
	})

	t.Run("pause changed retries and succeeds on refreshed state", func(t *testing.T) {
		store := &fakeLeaseStore{
			sandbox: db.EnvironmentSandbox{
				UUID: "sbx-3", OrganizationUUID: "org", WorkspaceUUID: "ws",
				State: "paused", PausePending: false, PhaseStartedAt: pauseAt, ProviderSandboxID: &providerID,
			},
		}
		provider := &fakeResumableProvider{}
		stale := db.EnvironmentSandbox{
			UUID: "sbx-3", OrganizationUUID: "org", WorkspaceUUID: "ws",
			State: "running", ProviderSandboxID: &providerID,
		}
		_, err := RenewLease(t.Context(), store, provider, stale, 30*time.Second, db.SandboxPhaseIdleRunning)
		if err != nil {
			t.Fatalf("RenewLease() error = %v", err)
		}
		if provider.setTimeoutCalls.Load() != 1 || provider.resumeCalls.Load() != 1 {
			t.Fatalf("calls setTimeout=%d resume=%d, want 1/1", provider.setTimeoutCalls.Load(), provider.resumeCalls.Load())
		}
	})
}

func TestRenewRunningLeaseNeverResumesPausedSandbox(t *testing.T) {
	providerID := "prov_hb"

	t.Run("rejects paused sandbox immediately without provider calls", func(t *testing.T) {
		store := &fakeLeaseStore{
			sandbox: db.EnvironmentSandbox{UUID: "sbx-paused", State: "paused", ProviderSandboxID: &providerID},
		}
		provider := &fakeResumableProvider{}
		_, err := RenewRunningLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
		if !errors.Is(err, db.ErrSandboxNotRunning) {
			t.Fatalf("err = %v, want ErrSandboxNotRunning", err)
		}
		if provider.setTimeoutCalls.Load() != 0 || provider.resumeCalls.Load() != 0 || store.transitionCalls.Load() != 0 {
			t.Fatalf("unexpected calls: setTimeout=%d resume=%d transitions=%d", provider.setTimeoutCalls.Load(), provider.resumeCalls.Load(), store.transitionCalls.Load())
		}
	})

	t.Run("concurrent pause before commit is never reversed", func(t *testing.T) {
		store := &fakeLeaseStore{
			sandbox: db.EnvironmentSandbox{UUID: "sbx-race", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID},
		}
		enteredSetTimeout := make(chan struct{})
		releaseSetTimeout := make(chan struct{})
		provider := &fakeResumableProvider{
			onSetTimeout: func() {
				close(enteredSetTimeout)
				<-releaseSetTimeout
			},
		}
		done := make(chan error, 1)
		go func() {
			_, err := RenewRunningLease(t.Context(), store, provider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
			done <- err
		}()
		<-enteredSetTimeout
		store.mu.Lock()
		store.sandbox.State = "paused"
		store.sandbox.PhaseState = db.SandboxPhasePaused
		store.sandbox.LeaseExpiresAt = nil
		store.mu.Unlock()
		close(releaseSetTimeout)

		if err := <-done; !errors.Is(err, db.ErrSandboxNotRunning) {
			t.Fatalf("late renewal err = %v, want ErrSandboxNotRunning", err)
		}
		if provider.resumeCalls.Load() != 0 {
			t.Fatalf("late heartbeat called ResumeSandbox %d times, want 0", provider.resumeCalls.Load())
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.sandbox.State != "paused" || store.sandbox.PhaseState != db.SandboxPhasePaused || store.sandbox.LeaseExpiresAt != nil {
			t.Fatalf("pause was reversed: %+v", store.sandbox)
		}
	})
}

func TestRenewLeaseOutOfOrderCompletionPreservesLaterExpiry(t *testing.T) {
	providerID := "prov_ooo"
	store := &fakeLeaseStore{
		sandbox: db.EnvironmentSandbox{UUID: "sbx-ooo", OrganizationUUID: "org", WorkspaceUUID: "ws", State: "running", ProviderSandboxID: &providerID},
	}
	podAStarted := make(chan struct{})
	releasePodA := make(chan struct{})
	podAProvider := &fakeResumableProvider{
		onSetTimeout: func() {
			close(podAStarted)
			<-releasePodA
		},
	}
	podBProvider := &fakeResumableProvider{}

	podADone := make(chan error, 1)
	go func() {
		_, err := RenewRunningLease(t.Context(), store, podAProvider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
		podADone <- err
	}()
	<-podAStarted
	time.Sleep(25 * time.Millisecond)

	podBStarted, err := RenewRunningLease(t.Context(), store, podBProvider, store.sandbox, 30*time.Second, db.SandboxPhaseToolExecuting)
	if err != nil {
		t.Fatalf("pod B renewal failed: %v", err)
	}
	wantExpiry := podBStarted.UTC().Add(30 * time.Second)
	close(releasePodA)
	if err := <-podADone; err != nil {
		t.Fatalf("pod A renewal failed: %v", err)
	}

	store.mu.Lock()
	gotExpiry := store.sandbox.LeaseExpiresAt
	store.mu.Unlock()
	if gotExpiry == nil || gotExpiry.Before(wantExpiry) {
		t.Fatalf("lease_expires_at = %v, shortened below pod B expiry %v", gotExpiry, wantExpiry)
	}
}
