package environments

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

type pauseStubProvider struct {
	e2bruntime.Provider
	pauseCalls atomic.Int32
	pauseErr   error
}

func (p *pauseStubProvider) Pause(context.Context, string) error {
	p.pauseCalls.Add(1)
	return p.pauseErr
}

func TestQuiesceSessionSandboxDryRunSuppressesLivePause(t *testing.T) {
	var logBuf bytes.Buffer
	provider := &pauseStubProvider{}
	runner := &Runner{
		provider: provider,
		logger:   slog.New(slog.NewTextHandler(&logBuf, nil)),
		cfg: config.Config{
			EnvironmentRunner: config.EnvironmentRunnerConfig{AgentMode: "brain"},
			SandboxLifecycle: config.SandboxLifecycleConfig{
				Enabled:          true,
				DryRun:           true,
				IdlePauseEnabled: true,
			},
		},
	}

	err := runner.QuiesceSessionSandbox(t.Context(), db.CodeSession{ExternalID: "cse_dry_run"})
	if err != nil {
		t.Fatalf("QuiesceSessionSandbox() error = %v", err)
	}
	if provider.pauseCalls.Load() != 0 {
		t.Fatalf("provider.Pause calls = %d, want 0 in dry run", provider.pauseCalls.Load())
	}
	if !strings.Contains(logBuf.String(), "sandbox idle pause skipped in dry run") {
		t.Fatalf("expected dry-run log entry, got %q", logBuf.String())
	}
}

func TestPauseProviderWithRetryTransientFailureDoesNotConfirmPause(t *testing.T) {
	origDelays := pauseRetryDelays
	pauseRetryDelays = nil
	t.Cleanup(func() { pauseRetryDelays = origDelays })

	t.Run("transient error returns unconfirmed", func(t *testing.T) {
		transientErr := errors.New("provider 503")
		provider := &pauseStubProvider{pauseErr: transientErr}
		runner := &Runner{provider: provider}
		confirmed, err := runner.pauseProviderWithRetry(t.Context(), db.EnvironmentSandbox{}, "prov_1")
		if confirmed || !errors.Is(err, transientErr) {
			t.Fatalf("pauseProviderWithRetry() = (%t, %v), want (false, %v)", confirmed, err, transientErr)
		}
	})

	t.Run("not found returns unconfirmed immediately", func(t *testing.T) {
		provider := &pauseStubProvider{pauseErr: sandboxruntime.ErrSandboxNotFound}
		runner := &Runner{provider: provider}
		confirmed, err := runner.pauseProviderWithRetry(t.Context(), db.EnvironmentSandbox{}, "prov_404")
		if confirmed || !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			t.Fatalf("pauseProviderWithRetry() = (%t, %v), want (false, ErrSandboxNotFound)", confirmed, err)
		}
		if provider.pauseCalls.Load() != 1 {
			t.Fatalf("pauseCalls = %d, want 1", provider.pauseCalls.Load())
		}
	})

	t.Run("success returns confirmed", func(t *testing.T) {
		provider := &pauseStubProvider{}
		runner := &Runner{provider: provider}
		confirmed, err := runner.pauseProviderWithRetry(t.Context(), db.EnvironmentSandbox{}, "prov_ok")
		if !confirmed || err != nil {
			t.Fatalf("pauseProviderWithRetry() = (%t, %v), want (true, nil)", confirmed, err)
		}
	})
}

func TestPreparationLeaseCarryOverUsesLastSuccessfulProviderAnchor(t *testing.T) {
	createStartedAt := time.Now().UTC().Add(-9 * time.Second)
	var lastRenewedNano atomic.Int64
	lastRenewedNano.Store(createStartedAt.UnixNano())
	ttl := 30 * time.Second

	leaseStarted := false
	_, stop, err := keepSandboxPreparationLease(t.Context(), ttl, func(context.Context) error {
		if !leaseStarted {
			leaseStarted = true
			if time.Since(createStartedAt) < ttl/3 {
				return nil
			}
		}
		lastRenewedNano.Store(time.Now().UTC().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatalf("keepSandboxPreparationLease() error = %v", err)
	}
	stop()

	carried := time.Unix(0, lastRenewedNano.Load()).UTC()
	if !carried.Equal(createStartedAt) {
		t.Fatalf("carried lease anchor = %v, want original createStartedAt %v", carried, createStartedAt)
	}
	remaining := carried.Add(ttl).Sub(time.Now().UTC())
	if remaining > 22*time.Second || remaining < 19*time.Second {
		t.Fatalf("remaining carried lease = %v, want ~21s", remaining)
	}
}

func TestPreparationLeaseHandoffWaitsForInFlightRefreshAndStopsFurtherRefreshes(t *testing.T) {
	initial := time.Now().UTC().Add(-2 * time.Second)
	var lastRenewedNano atomic.Int64
	lastRenewedNano.Store(initial.UnixNano())
	var calls atomic.Int32
	refreshEntered := make(chan struct{})
	releaseRefresh := make(chan struct{})
	var refreshedAt time.Time

	leaseCtx, stopTicker, stopAll, err := startSandboxPreparationLeaseLoop(t.Context(), 60*time.Millisecond, func(context.Context) error {
		n := calls.Add(1)
		if n == 1 {
			return nil
		}
		if n == 2 {
			refreshedAt = time.Now().UTC()
			close(refreshEntered)
			<-releaseRefresh
			lastRenewedNano.Store(refreshedAt.UnixNano())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("startSandboxPreparationLeaseLoop() error = %v", err)
	}
	defer stopAll()

	<-refreshEntered
	handoffDone := make(chan time.Time, 1)
	go func() {
		stopTicker()
		handoffDone <- time.Unix(0, lastRenewedNano.Load()).UTC()
	}()
	select {
	case got := <-handoffDone:
		t.Fatalf("handoff returned %v while in-flight refresh was still running", got)
	case <-time.After(25 * time.Millisecond):
	}
	close(releaseRefresh)

	got := <-handoffDone
	if !got.Equal(refreshedAt) {
		t.Fatalf("handoff lease timestamp = %v, want in-flight refreshedAt %v", got, refreshedAt)
	}
	if leaseCtx.Err() != nil {
		t.Fatalf("stopTicker unexpectedly cancelled leaseCtx: %v", leaseCtx.Err())
	}
	countAtHandoff := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != countAtHandoff {
		t.Fatalf("refresh calls continued after handoff: before=%d after=%d", countAtHandoff, calls.Load())
	}
}
