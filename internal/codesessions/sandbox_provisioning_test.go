package codesessions

import (
	"context"
	"errors"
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

type failingSandboxProvisioner struct{ err error }

func (p failingSandboxProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return db.EnvironmentSandbox{}, time.Time{}, p.err
}

type freshSandboxProvisioner struct {
	sandbox   db.EnvironmentSandbox
	timeoutAt time.Time
}

func (p freshSandboxProvisioner) EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return p.sandbox, p.timeoutAt, nil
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
