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

func sandboxHasUnexpiredLease(sandbox db.EnvironmentSandbox, now time.Time) bool {
	return sandbox.State == "running" && sandbox.LeaseExpiresAt != nil && sandbox.LeaseExpiresAt.After(now)
}

func (h *Handler) findResumableSandbox(ctx context.Context, codeSessionExternalID string) (db.EnvironmentSandbox, error) {
	if h.findResumableSandboxFunc != nil {
		return h.findResumableSandboxFunc(ctx, codeSessionExternalID)
	}
	if h.db == nil {
		return db.EnvironmentSandbox{}, db.ErrNotFound
	}
	return h.db.GetResumableEnvironmentSandboxForCodeSession(ctx, codeSessionExternalID)
}

func (h *Handler) loadScopedCodeSessionByUUID(ctx context.Context, organizationUUID, workspaceUUID, codeSessionUUID string) (db.CodeSession, bool, error) {
	if h.loadScopedCodeSessionByUUIDFunc != nil {
		return h.loadScopedCodeSessionByUUIDFunc(ctx, organizationUUID, workspaceUUID, codeSessionUUID)
	}
	if h.db == nil || codeSessionUUID == "" {
		return db.CodeSession{}, false, nil
	}
	return h.db.GetScopedCodeSessionByUUID(ctx, organizationUUID, workspaceUUID, codeSessionUUID)
}

func (h *Handler) loadScopedCodeSession(ctx context.Context, organizationUUID, workspaceUUID, codeSessionID string) (db.CodeSession, bool, error) {
	if h.loadScopedCodeSessionFunc != nil {
		return h.loadScopedCodeSessionFunc(ctx, organizationUUID, workspaceUUID, codeSessionID)
	}
	if h.db == nil || codeSessionID == "" {
		return db.CodeSession{}, false, nil
	}
	return h.db.GetScopedCodeSession(ctx, organizationUUID, workspaceUUID, codeSessionID)
}

func (h *Handler) ensureSandboxForPendingToolCall(ctx context.Context, scope db.SandboxToolCallScope, loaded *db.CodeSession) error {
	if h.service == nil || h.service.sandboxProvisioner == nil {
		return nil
	}
	if h.db == nil && h.findResumableSandboxFunc == nil {
		return nil
	}
	if sbx, err := h.findResumableSandbox(ctx, scope.CodeSessionID); err == nil && sandboxHasUnexpiredLease(sbx, time.Now()) {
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
	if (h.db == nil && h.findResumableSandboxFunc == nil) || scope.CodeSessionID == "" {
		return
	}
	extendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	sandbox, err := h.findResumableSandbox(extendCtx, scope.CodeSessionID)
	if err != nil {
		return
	}
	if sandbox.UUID != scope.SandboxUUID || sandbox.State != "running" || sandbox.PausePending {
		return
	}
	renewed := false
	if h.sandboxTimeoutExtender != nil && sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" {
		var renewErr error
		if renewed, renewErr = h.renewStaleRunningSandboxTimeout(extendCtx, sandbox, db.SandboxPhaseToolExecuting); renewErr != nil {
			if !errors.Is(renewErr, db.ErrSandboxNotRunning) && h.logger != nil {
				h.logger.WarnContext(extendCtx, "extend sandbox lease for tool call", "code_session_id", scope.CodeSessionID, "sandbox_id", sandbox.ExternalID, "error", renewErr)
			}
			return
		}
	}
	if !renewed && sandbox.PhaseState != db.SandboxPhaseToolExecuting && h.db != nil {
		_, _ = h.db.TransitionSandboxPhase(extendCtx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID,
			SandboxUUID: sandbox.UUID, NextState: "running", NextPhase: db.SandboxPhaseToolExecuting,
			RequireRunning: true, RequireRunningLease: true,
		})
	}
}

func (h *Handler) settleSandboxToolExecutionIfIdle(ctx context.Context, scope db.SandboxToolCallScope, callSandboxUUID *string) {
	if h.db == nil && h.settleSandboxToolExecutionFunc == nil {
		return
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	sandboxUUID := scope.SandboxUUID
	if sandboxUUID == "" && callSandboxUUID != nil {
		sandboxUUID = *callSandboxUUID
	}
	if sandboxUUID == "" && scope.CodeSessionID != "" {
		sandbox, err := h.findResumableSandbox(settleCtx, scope.CodeSessionID)
		if err != nil || sandbox.State != "running" {
			return
		}
		sandboxUUID = sandbox.UUID
	}
	if sandboxUUID == "" {
		return
	}
	if h.settleSandboxToolExecutionFunc != nil {
		_, _ = h.settleSandboxToolExecutionFunc(settleCtx, scope.OrganizationUUID, scope.WorkspaceUUID, sandboxUUID)
		return
	}
	_, _ = h.db.SettleSandboxToolExecutionIfIdle(settleCtx, scope.OrganizationUUID, scope.WorkspaceUUID, sandboxUUID)
}

func (h *Handler) handleTerminalToolCall(ctx context.Context, call db.SandboxToolCall, scope db.SandboxToolCallScope) {
	if !toolCallDone(call.State) {
		return
	}
	if scope.OrganizationUUID == "" {
		scope.OrganizationUUID = call.OrganizationUUID
	}
	if scope.WorkspaceUUID == "" {
		scope.WorkspaceUUID = call.WorkspaceUUID
	}
	var loadedSession *db.CodeSession
	if scope.CodeSessionID == "" && call.CodeSessionUUID != "" {
		resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		session, found, err := h.loadScopedCodeSessionByUUID(resolveCtx, scope.OrganizationUUID, scope.WorkspaceUUID, call.CodeSessionUUID)
		cancel()
		if err == nil && found {
			scope.CodeSessionID = session.ExternalID
			loadedSession = &session
		}
	}
	h.settleSandboxToolExecutionIfIdle(ctx, scope, call.SandboxUUID)
	h.scheduleSandboxQuiesceForSession(ctx, scope, loadedSession)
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

func (h *Handler) scheduleSandboxQuiesceIfIdle(ctx context.Context, scope db.SandboxToolCallScope) {
	h.scheduleSandboxQuiesceForSession(ctx, scope, nil)
}

func (h *Handler) scheduleSandboxQuiesceForSession(_ context.Context, scope db.SandboxToolCallScope, loaded *db.CodeSession) {
	if h.service == nil || h.service.sandboxProvisioner == nil || (loaded == nil && ((h.db == nil && h.loadScopedCodeSessionFunc == nil) || scope.CodeSessionID == "")) {
		return
	}
	var sessionCopy *db.CodeSession
	if loaded != nil {
		copyValue := *loaded
		sessionCopy = &copyValue
	}
	go func(target db.SandboxToolCallScope, preloaded *db.CodeSession) {
		quiesceCtx, cancel := context.WithTimeout(context.Background(), max(h.cfg.E2B.RequestTimeout*2, 60*time.Second))
		defer cancel()
		var session db.CodeSession
		if preloaded != nil {
			session = *preloaded
		} else {
			loadedSession, found, err := h.loadScopedCodeSession(quiesceCtx, target.OrganizationUUID, target.WorkspaceUUID, target.CodeSessionID)
			if err != nil || !found {
				return
			}
			session = loadedSession
		}
		if !usesBrainClaimTransport(session) {
			return
		}
		if quiesceErr := h.service.sandboxProvisioner.QuiesceSessionSandbox(quiesceCtx, session); quiesceErr != nil && h.logger != nil {
			h.logger.WarnContext(quiesceCtx, "quiesce idle session sandbox", "code_session_id", session.ExternalID, "error", quiesceErr)
		}
	}(scope, sessionCopy)
}
