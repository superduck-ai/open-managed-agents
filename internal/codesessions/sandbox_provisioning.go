package codesessions

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/singleflight"
)

const sandboxEnsureOrphanGrace = 5 * time.Second

type SandboxProvisioner interface {
	EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error)
	QuiesceSessionSandbox(context.Context, db.CodeSession) error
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
	_, err := h.ensureSessionSandboxWithResult(ctx, session, renew)
	return err
}

func (h *Handler) ensureSessionSandboxWithResult(ctx context.Context, session db.CodeSession, renew bool) (db.EnvironmentSandbox, error) {
	if h.service.sandboxProvisioner == nil {
		return db.EnvironmentSandbox{}, errSandboxUnavailable
	}
	provisioning := h.sandboxEnsures.DoChan(session.UUID, func() (any, error) {
		sandbox, timeoutAt, err := h.service.sandboxProvisioner.EnsureSessionSandbox(context.WithoutCancel(ctx), session)
		return ensuredSandbox{sandbox: sandbox, timeoutAt: timeoutAt}, err
	})
	var outcome singleflight.Result
	select {
	case <-ctx.Done():
		if h.db != nil {
			go func() {
				if late := <-provisioning; late.Err != nil {
					return
				}
				timer := time.NewTimer(sandboxEnsureOrphanGrace)
				defer timer.Stop()
				<-timer.C
				h.scheduleSandboxQuiesceIfIdle(context.Background(), db.SandboxToolCallScope{
					OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, CodeSessionID: session.ExternalID,
				})
			}()
		}
		return db.EnvironmentSandbox{}, errors.Join(errSandboxUnavailable, ctx.Err())
	case outcome = <-provisioning:
	}
	if outcome.Err != nil {
		return db.EnvironmentSandbox{}, errors.Join(errSandboxUnavailable, outcome.Err)
	}
	ensured, _ := outcome.Val.(ensuredSandbox)
	sandbox := ensured.sandbox
	if sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" && !ensured.timeoutAt.IsZero() {
		h.sandboxRenewals.record(*sandbox.ProviderSandboxID, ensured.timeoutAt, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
	}
	if renew {
		if _, err := h.renewStaleSandboxTimeout(ctx, sandbox); err != nil {
			return db.EnvironmentSandbox{}, err
		}
	}
	return sandbox, nil
}

func (h *Handler) ensureSandboxForPendingToolCall(ctx context.Context, scope db.SandboxToolCallScope, loaded *db.CodeSession) error {
	if h.db == nil || h.service.sandboxProvisioner == nil {
		return nil
	}
	if sbx, err := h.db.GetResumableEnvironmentSandboxForCodeSession(ctx, scope.CodeSessionID); err == nil && sbx.State == "running" {
		return nil
	}
	var session db.CodeSession
	if loaded != nil {
		session = *loaded
	} else {
		foundSession, found, err := h.db.GetScopedCodeSession(ctx, scope.OrganizationUUID, scope.WorkspaceUUID, scope.CodeSessionID)
		if err != nil {
			return err
		}
		if !found {
			return db.ErrNotFound
		}
		session = foundSession
	}
	_, err := h.ensureSessionSandboxWithResult(ctx, session, false)
	if err != nil && h.logger != nil {
		h.logger.WarnContext(ctx, "re-ensure sandbox for pending tool call", "code_session_id", session.ExternalID, "error", err)
	}
	return err
}

func sandboxLeaseFresh(sandbox db.EnvironmentSandbox, now time.Time, timeout time.Duration) bool {
	return sandbox.State == "running" && sandbox.LeaseExpiresAt != nil && timeout > 0 && sandbox.LeaseExpiresAt.Sub(now) > timeout-sandboxRenewalWindow(timeout)
}

func (h *Handler) extendSandboxForToolCall(ctx context.Context, scope db.SandboxToolCallScope) {
	if scope.CodeSessionID == "" {
		return
	}
	extendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	sandbox, err := h.db.GetResumableEnvironmentSandboxForCodeSession(extendCtx, scope.CodeSessionID)
	if err != nil {
		return
	}
	if sandbox.UUID != scope.SandboxUUID {
		return
	}
	renewed := false
	if h.sandboxTimeoutExtender != nil && sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" {
		var renewErr error
		if renewed, renewErr = h.renewStaleSandboxTimeout(extendCtx, sandbox); renewErr != nil {
			h.logger.WarnContext(extendCtx, "extend sandbox lease for tool call", "code_session_id", scope.CodeSessionID, "sandbox_id", sandbox.ExternalID, "error", renewErr)
			return
		}
	}
	if !renewed && (sandbox.State != "running" || sandbox.PhaseState != db.SandboxPhaseToolExecuting) {
		_, _ = h.db.TransitionSandboxPhase(extendCtx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID,
			SandboxUUID: sandbox.UUID, NextState: "running", NextPhase: db.SandboxPhaseToolExecuting,
			RequireRunningLease: true,
		})
	}
}

func (h *Handler) notifySandboxToolCallReady(sandboxUUID string) bool {
	if sandboxUUID == "" || h.service.sandboxProvisioner == nil {
		return false
	}
	notifier, ok := h.service.sandboxProvisioner.(interface{ NotifySandboxToolCallReady(string) bool })
	return ok && notifier.NotifySandboxToolCallReady(sandboxUUID)
}

func (h *Handler) scheduleDelayedToolCallReadyTouch(scope db.SandboxToolCallScope) {
	if h.db == nil || scope.SandboxUUID == "" {
		return
	}
	time.AfterFunc(100*time.Millisecond, func() {
		touchCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.db.TouchSandboxToolCallReady(touchCtx, scope)
	})
}

func (h *Handler) scheduleSandboxQuiesceIfIdle(_ context.Context, scope db.SandboxToolCallScope) {
	if h.db == nil || h.service.sandboxProvisioner == nil || scope.CodeSessionID == "" {
		return
	}
	go func(target db.SandboxToolCallScope) {
		quiesceCtx, cancel := context.WithTimeout(context.Background(), max(h.cfg.E2B.RequestTimeout*2, 60*time.Second))
		defer cancel()
		session, found, err := h.db.GetScopedCodeSession(quiesceCtx, target.OrganizationUUID, target.WorkspaceUUID, target.CodeSessionID)
		if err != nil || !found || !usesBrainClaimTransport(session) {
			return
		}
		if quiesceErr := h.service.sandboxProvisioner.QuiesceSessionSandbox(quiesceCtx, session); quiesceErr != nil {
			h.logger.WarnContext(quiesceCtx, "quiesce idle session sandbox", "code_session_id", session.ExternalID, "error", quiesceErr)
		}
	}(scope)
}
