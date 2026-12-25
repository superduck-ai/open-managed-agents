package portgateway

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"

	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

const (
	sandboxRunning      = "running"
	sandboxCreating     = "creating"
	defaultWakeTimeout  = 30 * time.Second
	wakeCoordOpTimeout  = time.Second
	wakeOutcomeNotFound = "not_found"
)

type wakeOutcome struct {
	err           error
	notFound      bool
	skippedRemote bool
	attempts      int
	startedAt     time.Time
	finishedAt    time.Time
}

func (g *Gateway) connect(ctx context.Context, resolved target) (porttunnel.Tunnel, bool, *gatewayError) {
	codeSessionUUID := resolved.session.CodeSessionUUID
	tunnel, err := g.router.Lookup(ctx, codeSessionUUID)
	if err == nil {
		return tunnel, false, nil
	}
	if !errors.Is(err, porttunnel.ErrNoTunnel) {
		return nil, false, tunnelDisconnected(err)
	}
	return g.connectAfterWake(ctx, resolved)
}

func (g *Gateway) connectAfterWake(ctx context.Context, resolved target) (porttunnel.Tunnel, bool, *gatewayError) {
	connectStart := time.Now()
	connectCtx, connectSpan := telemetry.Start(ctx, "oma.portgateway.connect", targetSpanAttrs(resolved)...)
	defer connectSpan.End()

	waitCtx, cancelWait := context.WithTimeout(connectCtx, g.effectiveWakeTimeout())
	defer cancelWait()

	online := g.startWaitOnline(waitCtx, resolved)
	outcome, onlineErr, gotOnline := g.raceWakeAndOnline(connectCtx, waitCtx, resolved, online)
	if !gotOnline {
		if outcome.notFound {
			cancelWait()
			g.finishConnectFailure(connectCtx, connectSpan, resolved, connectStart, outcome, wakeOutcomeNotFound, outcome.err)
			return nil, true, sandboxUnavailable(outcome.err)
		}
		onlineErr = <-online
	}
	if onlineErr != nil {
		cause := cmp.Or(outcome.err, onlineErr)
		g.finishConnectFailure(connectCtx, connectSpan, resolved, connectStart, outcome, telemetry.Outcome(cause), cause)
		return nil, true, waking(cause)
	}
	tunnel, err := g.router.Lookup(connectCtx, resolved.session.CodeSessionUUID)
	if err != nil {
		g.finishConnectFailure(connectCtx, connectSpan, resolved, connectStart, outcome, telemetry.OutcomeError, err)
		return nil, true, waking(err)
	}
	if outcome.err == nil && resolved.session.SandboxState == sandboxRunning {
		g.renewals.allow(resolved.session.ProviderSandboxID, time.Now())
	}
	g.finishConnectSuccess(connectCtx, connectSpan, resolved, connectStart, outcome)
	return tunnel, true, nil
}

func (g *Gateway) startWaitOnline(waitCtx context.Context, resolved target) <-chan error {
	online := make(chan error, 1)
	go func() {
		startedAt := time.Now()
		spanCtx, span := telemetry.Start(waitCtx, "oma.portgateway.wait_online", targetSpanAttrs(resolved)...)
		err := g.router.WaitOnline(spanCtx, resolved.session.CodeSessionUUID)
		outcome := telemetry.Outcome(err)
		recordWakeStageMetric(spanCtx, "wait_online", time.Since(startedAt), outcome)
		span.SetAttributes(telemetry.AttrOutcome.String(outcome))
		telemetry.SetErrorStatus(span, err)
		span.End()
		online <- err
	}()
	return online
}

func (g *Gateway) raceWakeAndOnline(connectCtx, waitCtx context.Context, resolved target, online <-chan error) (wakeOutcome, error, bool) {
	if resolved.session.SandboxState != sandboxRunning {
		return wakeOutcome{}, <-online, true
	}
	for {
		wakeDone := make(chan wakeOutcome, 1)
		go func() {
			wakeDone <- g.wake(connectCtx, resolved)
		}()
		select {
		case err := <-online:
			return wakeOutcome{}, err, true
		case outcome := <-wakeDone:
			if !outcome.skippedRemote {
				return outcome, nil, false
			}
			timer := time.NewTimer(g.remoteWakeTakeoverDelay)
			select {
			case err := <-online:
				timer.Stop()
				return outcome, err, true
			case <-timer.C:
				if waitCtx.Err() != nil {
					return outcome, waitCtx.Err(), true
				}
			case <-waitCtx.Done():
				timer.Stop()
				return outcome, waitCtx.Err(), true
			}
		}
	}
}

func (g *Gateway) finishConnectSuccess(ctx context.Context, span interface{ SetAttributes(...attribute.KeyValue) }, resolved target, connectStart time.Time, outcome wakeOutcome) {
	now := time.Now()
	if resolved.session.SandboxState == sandboxRunning {
		recordWakeMetric(ctx, now.Sub(connectStart), telemetry.OutcomeOK)
	}
	if !outcome.finishedAt.IsZero() && now.After(outcome.finishedAt) {
		recordWakeStageMetric(ctx, "tunnel_reconnect", now.Sub(outcome.finishedAt), telemetry.OutcomeOK)
	}
	span.SetAttributes(telemetry.AttrOutcome.String(telemetry.OutcomeOK))
}

func (g *Gateway) finishConnectFailure(ctx context.Context, span interface {
	SetAttributes(...attribute.KeyValue)
}, resolved target, connectStart time.Time, outcome wakeOutcome, status string, err error) {
	now := time.Now()
	total := now.Sub(connectStart)
	if resolved.session.SandboxState == sandboxRunning {
		recordWakeMetric(ctx, total, status)
	}
	if !outcome.finishedAt.IsZero() && now.After(outcome.finishedAt) {
		recordWakeStageMetric(ctx, "tunnel_reconnect", now.Sub(outcome.finishedAt), status)
	}
	span.SetAttributes(telemetry.AttrOutcome.String(status))
	if status != wakeOutcomeNotFound && ctx.Err() == nil {
		wakeMs := int64(0)
		if !outcome.startedAt.IsZero() && !outcome.finishedAt.IsZero() {
			wakeMs = outcome.finishedAt.Sub(outcome.startedAt).Milliseconds()
		}
		g.logger.WarnContext(ctx, "session port wake failed",
			"session_id", resolved.session.SessionExternalID,
			"code_session_id", resolved.session.CodeSessionExternalID,
			"sandbox_id", resolved.session.ProviderSandboxID,
			"port", resolved.address.Port,
			"outcome", status,
			"wake_attempts", outcome.attempts,
			"wake_duration_ms", wakeMs,
			"total_duration_ms", total.Milliseconds(),
			"error", err,
		)
	}
}

func retryWhenOwnerGone[T any](ctx context.Context, g *Gateway, resolved target, tunnel porttunnel.Tunnel, call func(porttunnel.Tunnel) (T, error)) (T, porttunnel.Tunnel, error) {
	result, err := call(tunnel)
	if !errors.Is(err, porttunnel.ErrTunnelGone) {
		return result, tunnel, err
	}
	tunnel, _, failure := g.connect(ctx, resolved)
	if failure != nil {
		var zero T
		return zero, nil, failure
	}
	result, err = call(tunnel)
	return result, tunnel, err
}

func (g *Gateway) wake(triggerCtx context.Context, resolved target) wakeOutcome {
	providerSandboxID := resolved.session.ProviderSandboxID
	value, _, _ := g.wakes.Do(providerSandboxID, func() (any, error) {
		return g.runWakeLoop(triggerCtx, resolved), nil
	})
	if outcome, ok := value.(wakeOutcome); ok {
		return outcome
	}
	return wakeOutcome{}
}

func (g *Gateway) runWakeLoop(triggerCtx context.Context, resolved target) wakeOutcome {
	providerSandboxID := resolved.session.ProviderSandboxID
	wakeTimeout := g.effectiveWakeTimeout()
	wakeCtx, cancel := context.WithTimeout(context.Background(), wakeTimeout)
	defer cancel()

	wakeCtx, wakeSpan := telemetry.StartRoot(wakeCtx, "oma.portgateway.wake", telemetry.TraceParent(triggerCtx), targetSpanAttrs(resolved)...)
	defer wakeSpan.End()

	startedAt := time.Now()
	holder, acquired := g.acquireWakeLease(wakeCtx, providerSandboxID)
	if !acquired {
		recordWakeAttemptMetric(wakeCtx, "skipped_remote")
		wakeSpan.SetAttributes(telemetry.AttrOutcome.String("skipped_remote"))
		return wakeOutcome{skippedRemote: true, startedAt: startedAt, finishedAt: time.Now()}
	}
	stopRenewal := g.keepWakeLease(wakeCtx, providerSandboxID, holder)
	var lastErr error
	releaseLease := true
	defer func() {
		stopRenewal()
		if lastErr != nil {
			g.renewals.forget(providerSandboxID)
		}
		if releaseLease && holder != "" {
			g.releaseWakeLease(providerSandboxID, holder)
		}
	}()

	for attempt := 1; ; attempt++ {
		if _, err := g.router.Lookup(wakeCtx, resolved.session.CodeSessionUUID); err == nil {
			releaseLease = false
			wakeSpan.SetAttributes(telemetry.AttrOutcome.String(telemetry.OutcomeOK))
			return wakeOutcome{err: lastErr, attempts: attempt - 1, startedAt: startedAt, finishedAt: time.Now()}
		}
		attemptStart := time.Now()
		err := g.sandboxes.SetTimeout(wakeCtx, providerSandboxID, g.sandboxTimeout)
		lastErr = err
		attemptDur := time.Since(attemptStart)
		attemptOutcome := wakeAttemptOutcome(err)
		recordWakeAttemptMetric(wakeCtx, attemptOutcome)
		recordWakeStageMetric(wakeCtx, "resume", attemptDur, attemptOutcome)
		if err == nil {
			g.renewals.allow(providerSandboxID, time.Now())
			releaseLease = false
			wakeSpan.SetAttributes(telemetry.AttrOutcome.String(telemetry.OutcomeOK))
			return wakeOutcome{attempts: attempt, startedAt: startedAt, finishedAt: time.Now()}
		}
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			wakeSpan.SetAttributes(telemetry.AttrOutcome.String(wakeOutcomeNotFound))
			telemetry.SetErrorStatus(wakeSpan, err)
			return wakeOutcome{err: err, notFound: true, attempts: attempt, startedAt: startedAt, finishedAt: time.Now()}
		}
		g.logger.WarnContext(wakeCtx, "wake session port sandbox",
			"session_id", resolved.session.SessionExternalID,
			"sandbox_id", providerSandboxID,
			"attempt", attempt,
			"max_attempts", g.wakeMaxAttempts,
			"duration_ms", attemptDur.Milliseconds(),
			"error", err,
		)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || attempt >= g.wakeMaxAttempts {
			wakeSpan.SetAttributes(telemetry.AttrOutcome.String(attemptOutcome))
			telemetry.SetErrorStatus(wakeSpan, err)
			return wakeOutcome{err: err, attempts: attempt, startedAt: startedAt, finishedAt: time.Now()}
		}
		if !g.waitWakeRetryDelay(wakeCtx, attempt) {
			wakeSpan.SetAttributes(telemetry.AttrOutcome.String(telemetry.Outcome(wakeCtx.Err())))
			telemetry.SetErrorStatus(wakeSpan, wakeCtx.Err())
			return wakeOutcome{err: err, attempts: attempt, startedAt: startedAt, finishedAt: time.Now()}
		}
	}
}

func (g *Gateway) acquireWakeLease(ctx context.Context, sandboxID string) (string, bool) {
	if g.wakeCoordinator == nil {
		return "", true
	}
	holder := uuid.NewString()
	opCtx, cancel := context.WithTimeout(ctx, wakeCoordOpTimeout)
	defer cancel()
	acquired, err := g.wakeCoordinator.TryAcquire(opCtx, sandboxID, holder, g.wakeLeaseTTL)
	if err != nil {
		g.logger.WarnContext(ctx, "acquire session port wake lease", "sandbox_id", sandboxID, "error", err)
		return "", true
	}
	if !acquired {
		return "", false
	}
	return holder, true
}

func (g *Gateway) keepWakeLease(ctx context.Context, sandboxID, holder string) func() {
	if holder == "" {
		return func() {}
	}
	renewCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(g.wakeLeaseTTL / 3)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if !g.renewWakeLease(renewCtx, sandboxID, holder) {
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (g *Gateway) renewWakeLease(ctx context.Context, sandboxID, holder string) bool {
	opCtx, cancel := context.WithTimeout(ctx, wakeCoordOpTimeout)
	defer cancel()
	held, err := g.wakeCoordinator.Renew(opCtx, sandboxID, holder, g.wakeLeaseTTL)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		g.logger.WarnContext(ctx, "renew session port wake lease", "sandbox_id", sandboxID, "error", err)
		return true
	}
	if !held {
		g.logger.WarnContext(ctx, "session port wake lease lost", "sandbox_id", sandboxID)
	}
	return held
}

func (g *Gateway) releaseWakeLease(sandboxID, holder string) {
	if g.wakeCoordinator == nil {
		return
	}
	opCtx, cancel := context.WithTimeout(context.Background(), wakeCoordOpTimeout)
	defer cancel()
	if err := g.wakeCoordinator.Release(opCtx, sandboxID, holder); err != nil {
		g.logger.WarnContext(opCtx, "release session port wake lease", "sandbox_id", sandboxID, "error", err)
	}
}

func (g *Gateway) waitWakeRetryDelay(ctx context.Context, attempt int) bool {
	delay := g.wakeRetryBaseDelay
	for step := 1; step < attempt && delay < g.wakeRetryMaxDelay; step++ {
		delay *= 2
	}
	if delay > g.wakeRetryMaxDelay {
		delay = g.wakeRetryMaxDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (g *Gateway) effectiveWakeTimeout() time.Duration {
	return cmp.Or(g.cfg.WakeTimeout, defaultWakeTimeout)
}

func wakeAttemptOutcome(err error) string {
	if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		return wakeOutcomeNotFound
	}
	return telemetry.Outcome(err)
}
