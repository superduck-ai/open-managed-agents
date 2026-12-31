package codesessions

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/singleflight"
)

type SandboxProvisioner interface {
	EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error)
}

type ensuredSandbox struct {
	sandbox   db.EnvironmentSandbox
	timeoutAt time.Time
}

func (s *Service) WithSandboxProvisioner(provisioner SandboxProvisioner) *Service {
	s.sandboxProvisioner = provisioner
	return s
}

func (h *Handler) ensureSessionSandbox(ctx context.Context, session db.CodeSession, renew bool) error {
	if h.service.sandboxProvisioner == nil {
		return errSandboxUnavailable
	}
	provisioning := h.sandboxEnsures.DoChan(session.UUID, func() (any, error) {
		sandbox, timeoutAt, err := h.service.sandboxProvisioner.EnsureSessionSandbox(context.WithoutCancel(ctx), session)
		return ensuredSandbox{sandbox: sandbox, timeoutAt: timeoutAt}, err
	})
	var outcome singleflight.Result
	select {
	case <-ctx.Done():
		return errors.Join(errSandboxUnavailable, ctx.Err())
	case outcome = <-provisioning:
	}
	if outcome.Err != nil {
		return errors.Join(errSandboxUnavailable, outcome.Err)
	}
	ensured, _ := outcome.Val.(ensuredSandbox)
	sandbox := ensured.sandbox
	if sandbox.ProviderSandboxID != nil && !ensured.timeoutAt.IsZero() {
		h.sandboxRenewals.record(*sandbox.ProviderSandboxID, ensured.timeoutAt, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
	}
	if renew {
		if err := h.renewStaleSandboxTimeout(ctx, sandbox); err != nil {
			return err
		}
	}
	return nil
}
