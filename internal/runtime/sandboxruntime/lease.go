package sandboxruntime

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type LeaseStore interface {
	GetEnvironmentSandboxByUUID(context.Context, string, string, string) (db.EnvironmentSandbox, error)
	TransitionSandboxPhase(context.Context, db.SandboxPhaseTransition) (db.SandboxPhaseDelta, error)
}

type TimeoutExtender interface {
	SetTimeout(context.Context, string, time.Duration) error
}

type sandboxResumer interface {
	ResumeSandbox(context.Context, string, time.Duration) error
}

type runningTimeoutExtender interface {
	SetRunningTimeout(context.Context, string, time.Duration) error
}

func FreshRunningLease(sandbox db.EnvironmentSandbox, now time.Time, ttl time.Duration) (time.Time, bool) {
	if sandbox.State != "running" || sandbox.PausePending || sandbox.LeaseExpiresAt == nil || ttl <= 0 {
		return time.Time{}, false
	}
	if sandbox.LeaseExpiresAt.Sub(now) <= ttl-ttl/3 {
		return time.Time{}, false
	}
	return sandbox.LeaseExpiresAt.Add(-ttl), true
}

func RenewLease(ctx context.Context, store LeaseStore, provider TimeoutExtender, sandbox db.EnvironmentSandbox, ttl time.Duration, phase string) (time.Time, error) {
	if sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return time.Time{}, db.ErrSandboxNotRunning
	}
	id := *sandbox.ProviderSandboxID
	for attempt := range 3 {
		if attempt > 0 || sandbox.PausePending || (sandbox.State == "paused" && sandbox.PhaseStartedAt.IsZero() && sandbox.UUID != "") {
			latest, err := waitForPause(ctx, store, sandbox)
			if err != nil {
				return time.Time{}, err
			}
			sandbox = latest
		}
		renew := provider.SetTimeout
		var pauseAt time.Time
		if sandbox.State == "paused" {
			pauseAt = sandbox.PhaseStartedAt
			if resumer, ok := provider.(sandboxResumer); ok {
				renew = resumer.ResumeSandbox
			}
		}
		started := time.Now()
		if err := renew(ctx, id, ttl); err != nil {
			return time.Time{}, err
		}
		if sandbox.UUID == "" || store == nil {
			return started, nil
		}
		expires := started.UTC().Add(ttl)
		_, err := store.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID, SandboxUUID: sandbox.UUID,
			NextState: "running", NextPhase: phase, LeaseExpiresAt: &expires, RequireResumable: true, ExpectedPauseAt: pauseAt,
		})
		if !errors.Is(err, db.ErrSandboxPauseChanged) {
			return started, err
		}
	}
	return time.Time{}, db.ErrSandboxPauseChanged
}

func RenewRunningLease(ctx context.Context, store LeaseStore, provider TimeoutExtender, sandbox db.EnvironmentSandbox, ttl time.Duration, phase string) (time.Time, error) {
	if sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" || sandbox.State != "running" || sandbox.PausePending {
		return time.Time{}, db.ErrSandboxNotRunning
	}
	extend := provider.SetTimeout
	if runningOnly, ok := provider.(runningTimeoutExtender); ok {
		extend = runningOnly.SetRunningTimeout
	}
	started := time.Now()
	if err := extend(ctx, *sandbox.ProviderSandboxID, ttl); err != nil {
		return time.Time{}, err
	}
	if sandbox.UUID == "" || store == nil {
		return started, nil
	}
	expires := started.UTC().Add(ttl)
	_, err := store.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
		OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID, SandboxUUID: sandbox.UUID,
		NextState: "running", NextPhase: phase, LeaseExpiresAt: &expires, RequireRunning: true,
	})
	return started, err
}

func waitForPause(ctx context.Context, store LeaseStore, sandbox db.EnvironmentSandbox) (db.EnvironmentSandbox, error) {
	for {
		latest, err := store.GetEnvironmentSandboxByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
		if err != nil {
			return db.EnvironmentSandbox{}, err
		}
		if latest.ProviderSandboxID == nil || *latest.ProviderSandboxID != *sandbox.ProviderSandboxID || (latest.State != "running" && latest.State != "paused") {
			return db.EnvironmentSandbox{}, db.ErrSandboxNotRunning
		}
		if !latest.PausePending {
			return latest, nil
		}
		select {
		case <-ctx.Done():
			return db.EnvironmentSandbox{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
