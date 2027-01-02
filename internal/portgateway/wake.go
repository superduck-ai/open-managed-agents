package portgateway

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/porttunnel"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
)

const (
	sandboxRunning  = "running"
	sandboxPaused   = "paused"
	sandboxCreating = "creating"
)

func (g *Gateway) connect(ctx context.Context, resolved *target) (porttunnel.Tunnel, *gatewayError) {
	codeSessionUUID := resolved.session.CodeSessionUUID
	tunnel, err := g.router.Lookup(ctx, codeSessionUUID)
	if err == nil {
		return tunnel, nil
	}
	if !errors.Is(err, porttunnel.ErrNoTunnel) {
		return nil, tunnelDisconnected(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, g.cfg.WakeTimeout)
	defer cancel()
	online := make(chan error, 1)
	go func() { online <- g.router.WaitOnline(waitCtx, codeSessionUUID) }()
	if resolved.session.SandboxState == sandboxRunning || resolved.session.SandboxState == sandboxPaused {
		err := g.wake(*resolved)
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return nil, sandboxUnavailable(err)
		}
		if err == nil {
			resolved.session.SandboxState = sandboxRunning
		}
	}
	if err := <-online; err != nil {
		return nil, waking(err)
	}
	tunnel, err = g.router.Lookup(ctx, codeSessionUUID)
	if err != nil {
		return nil, waking(err)
	}
	return tunnel, nil
}

func retryWhenOwnerGone[T any](ctx context.Context, g *Gateway, resolved target, tunnel porttunnel.Tunnel, call func(porttunnel.Tunnel) (T, error)) (T, porttunnel.Tunnel, error) {
	result, err := call(tunnel)
	if !errors.Is(err, porttunnel.ErrTunnelGone) {
		return result, tunnel, err
	}
	tunnel, failure := g.connect(ctx, &resolved)
	if failure != nil {
		var zero T
		return zero, nil, failure
	}
	result, err = call(tunnel)
	return result, tunnel, err
}

func (g *Gateway) wake(resolved target) error {
	providerSandboxID := resolved.session.ProviderSandboxID
	_, err, _ := g.wakes.Do(providerSandboxID, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), g.cfg.WakeTimeout)
		defer cancel()
		latest, ok, err := g.canRenewSandbox(ctx, resolved.session)
		if err != nil {
			g.recentWakes.forget(providerSandboxID)
			g.logger.WarnContext(ctx, "lookup session port sandbox before wake", "session_id", resolved.session.SessionExternalID, "error", err)
			return nil, err
		}
		if !ok {
			return nil, sandboxruntime.ErrSandboxNotFound
		}
		if latest.SandboxState == sandboxRunning && !g.recentWakes.allow(providerSandboxID, time.Now()) {
			return nil, nil
		}
		err = g.renewPortServingLease(ctx, latest)
		if err == nil {
			now := time.Now()
			g.renewals.mark(providerSandboxID, now)
			if latest.SandboxState == sandboxPaused {
				g.recentWakes.forget(providerSandboxID)
				g.recentWakes.allow(providerSandboxID, now)
			}
		} else {
			g.recentWakes.forget(providerSandboxID)
			if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
				g.renewals.forget(providerSandboxID)
				g.logger.WarnContext(ctx, "wake session port sandbox", "session_id", resolved.session.SessionExternalID, "error", err)
			}
		}
		return nil, err
	})
	return err
}
