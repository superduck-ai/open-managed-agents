package environments

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

type sandboxAttributionInstruments struct {
	lifetimeMS   metric.Int64Counter
	pauseActions metric.Int64Counter
}

var sandboxAttributionMetrics = telemetry.NewInstruments(func(meter metric.Meter) sandboxAttributionInstruments {
	return sandboxAttributionInstruments{
		lifetimeMS:   telemetry.Counter(meter, "oma.sandbox.lifetime.ms", "ms", "Attributed sandbox lifetime milliseconds by phase"),
		pauseActions: telemetry.Counter(meter, "oma.sandbox.pause.actions", "{pause}", "Explicit sandbox pause actions by reason"),
	}
})

func RecordSandboxAttributionDelta(ctx context.Context, delta db.SandboxPhaseDelta) {
	if delta.TotalMS() <= 0 {
		return
	}
	c := sandboxAttributionMetrics.Get().lifetimeMS
	for _, p := range []struct {
		name string
		ms   int64
	}{
		{db.SandboxPhasePreparing, delta.PreparingMS}, {db.SandboxPhaseToolExecuting, delta.ToolExecutingMS},
		{db.SandboxPhasePortServing, delta.PortServingMS}, {db.SandboxPhaseIdleRunning, delta.IdleRunningMS},
		{db.SandboxPhasePaused, delta.PausedMS}, {db.SandboxPhaseStopping, delta.StoppingMS},
	} {
		if p.ms > 0 {
			c.Add(ctx, p.ms, metric.WithAttributes(attribute.String("oma.sandbox.phase", p.name)))
		}
	}
}

func recordSandboxPauseAction(ctx context.Context, reason string) {
	sandboxAttributionMetrics.Get().pauseActions.Add(ctx, 1, metric.WithAttributes(attribute.String("oma.pause.reason", reason)))
}

const sandboxToolCallReadyFlushTime = 2 * time.Second

var (
	sandboxCleanupTimeout       = 10 * time.Second
	sandboxKillTimeout          = 15 * time.Second
	sandboxFinishCleanupTimeout = 10 * time.Second
	pauseRetryDelays            = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
)

func (r *Runner) sandboxTimeout() time.Duration {
	if r != nil && r.cfg.E2B.SandboxTimeout > 0 {
		return r.cfg.E2B.SandboxTimeout
	}
	return 20 * time.Second
}

func drainAndKillProviderSandbox(ctx context.Context, _ *db.DB, provider e2bruntime.Provider, _ db.EnvironmentSandbox, providerSandboxID string) (bool, error) {
	if providerSandboxID == "" {
		return true, nil
	}
	if err := provider.Kill(ctx, providerSandboxID); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runner) publishNotification(subject string, payload []byte, warnMsg, idField, idVal string) bool {
	if r == nil || r.notifications == nil {
		return false
	}
	if err := r.notifications.Publish(subject, payload); err != nil {
		if r.logger != nil {
			r.logger.Warn(warnMsg, idField, idVal, "error", err)
		}
		return false
	}
	return true
}

func (r *Runner) NotifySandboxToolCallReady(sandboxUUID string) bool {
	if r == nil || sandboxUUID == "" {
		return false
	}
	return r.publishNotification("oma.sbx."+sandboxUUID+".ready", nil, "sandbox tool call ready notification failed", "sandbox_id", sandboxUUID)
}

func (r *Runner) QuiesceSessionSandbox(ctx context.Context, code db.CodeSession) error {
	if r == nil || !r.cfg.SandboxLifecycle.IdlePauseEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	if r.cfg.SandboxLifecycle.DryRun {
		if r.logger != nil {
			r.logger.InfoContext(ctx, "sandbox idle pause skipped in dry run", "code_session_id", code.ExternalID)
		}
		return nil
	}
	sandbox, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if sandbox.State != "running" || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return nil
	}
	providerID := *sandbox.ProviderSandboxID
	pauseCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	startedAt, prevLeaseExpiresAt, paused, err := r.db.TryPauseSandboxIfIdle(pauseCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !paused {
		return err
	}
	if r.publishNotification("oma.sbx."+sandbox.UUID+".paused", nil, "sandbox pause notification failed", "sandbox_id", sandbox.UUID) {
		flushCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_ = r.notifications.FlushWithContext(flushCtx)
		cancel()
	}
	sandbox.PhaseStartedAt = startedAt
	confirmed, pauseErr := r.pauseProviderWithRetry(pauseCtx, sandbox, providerID)
	if pauseErr != nil {
		if !errors.Is(pauseErr, sandboxruntime.ErrSandboxNotFound) {
			if r.logger != nil {
				r.logger.WarnContext(ctx, "pause sandbox failed transiently", "sandbox_id", sandbox.UUID, "provider_sandbox_id", providerID, "error", pauseErr)
			}
			restoreLease := prevLeaseExpiresAt
			if restoreLease == nil {
				fallback := startedAt.Add(r.sandboxTimeout())
				restoreLease = &fallback
			}
			finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer finish()
			_, _ = r.db.AbortSandboxPause(finishCtx, sandbox, restoreLease)
			return pauseErr
		}
		claimed, err := r.destroyFailedPausedSandbox(ctx, sandbox)
		if err != nil {
			return errors.Join(pauseErr, err)
		}
		if claimed {
			return pauseErr
		}
		finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer finish()
		_, _ = r.db.FinishSandboxPause(finishCtx, sandbox)
		return nil
	}
	if !confirmed {
		return nil
	}
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	finished, err := r.db.FinishSandboxPause(finishCtx, sandbox)
	if err != nil {
		return err
	}
	if finished {
		recordSandboxPauseAction(ctx, "tool_quiescent")
	}
	return nil
}

func (r *Runner) destroyFailedPausedSandbox(ctx context.Context, sandbox db.EnvironmentSandbox) (bool, error) {
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sandboxKillTimeout)
	defer cancel()
	claimed, err := r.db.BeginSandboxDestruction(killCtx, sandbox, "pause_failed")
	if err != nil || !claimed {
		return false, err
	}
	if err := r.provider.Kill(killCtx, *sandbox.ProviderSandboxID); err != nil {
		return true, err
	}
	return true, r.db.CompleteSandboxDestruction(killCtx, sandbox)
}

func (r *Runner) pauseProviderWithRetry(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	var lastErr error
	for attempt := 0; attempt <= len(pauseRetryDelays); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(pauseRetryDelays[attempt-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, ctx.Err()
			case <-timer.C:
			}
			latest, err := r.db.GetEnvironmentSandboxByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
			if err != nil {
				return false, err
			}
			if !latest.PausePending || latest.State != "paused" || !latest.PhaseStartedAt.Equal(sandbox.PhaseStartedAt) {
				return false, nil
			}
		}
		err := r.provider.Pause(ctx, providerID)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return false, err
		}
		lastErr = err
	}
	return false, lastErr
}
