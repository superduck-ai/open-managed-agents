package codesessions

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/singleflight"
)

const sandboxEnsureOrphanGrace = 5 * time.Second

type sandboxEnsureTracker struct {
	mu      sync.Mutex
	active  map[string]int
	cancels map[string]context.CancelFunc
}

func (t *sandboxEnsureTracker) enter(sessionUUID string) func() {
	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]int)
	}
	t.active[sessionUUID]++
	cancel := t.cancels[sessionUUID]
	delete(t.cancels, sessionUUID)
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.active[sessionUUID] > 1 {
				t.active[sessionUUID]--
			} else {
				delete(t.active, sessionUUID)
			}
			t.mu.Unlock()
		})
	}
}

func (t *sandboxEnsureTracker) beginOrphanGrace(sessionUUID string) (context.Context, func(), bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active[sessionUUID] > 0 {
		return nil, nil, false
	}
	if t.cancels == nil {
		t.cancels = make(map[string]context.CancelFunc)
	}
	if prev := t.cancels[sessionUUID]; prev != nil {
		prev()
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancels[sessionUUID] = cancel
	return ctx, func() {
		cancel()
		t.mu.Lock()
		delete(t.cancels, sessionUUID)
		t.mu.Unlock()
	}, true
}

func (t *sandboxEnsureTracker) isActive(sessionUUID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[sessionUUID] > 0
}

type SandboxProvisioner interface {
	EnsureSessionSandbox(context.Context, db.CodeSession) (db.EnvironmentSandbox, time.Time, error)
	QuiesceSessionSandbox(context.Context, db.CodeSession) error
	CancelSessionSandboxQuiesce(string)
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
	leave := h.sandboxEnsureState.enter(session.UUID)
	defer leave()
	h.service.sandboxProvisioner.CancelSessionSandboxQuiesce(session.UUID)
	provisioning := h.sandboxEnsures.DoChan(session.UUID, func() (any, error) {
		sandbox, timeoutAt, err := h.service.sandboxProvisioner.EnsureSessionSandbox(context.WithoutCancel(ctx), session)
		return ensuredSandbox{sandbox: sandbox, timeoutAt: timeoutAt}, err
	})
	var outcome singleflight.Result
	select {
	case <-ctx.Done():
		leave()
		if h.db != nil {
			go h.quiesceOrphanedEnsureIfUnclaimed(session, provisioning)
		}
		return errors.Join(errSandboxUnavailable, ctx.Err())
	case outcome = <-provisioning:
	}
	if outcome.Err != nil {
		return errors.Join(errSandboxUnavailable, outcome.Err)
	}
	ensured, _ := outcome.Val.(ensuredSandbox)
	sandbox := ensured.sandbox
	if sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" && !ensured.timeoutAt.IsZero() {
		h.sandboxRenewals.record(*sandbox.ProviderSandboxID, ensured.timeoutAt, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
	}
	if renew {
		if err := h.renewStaleSandboxTimeout(ctx, sandbox); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) quiesceOrphanedEnsureIfUnclaimed(session db.CodeSession, provisioning <-chan singleflight.Result) {
	late := <-provisioning
	if late.Err != nil || h.db == nil {
		return
	}
	graceCtx, cleanup, ok := h.sandboxEnsureState.beginOrphanGrace(session.UUID)
	if !ok {
		return
	}
	defer cleanup()
	timer := time.NewTimer(sandboxEnsureOrphanGrace)
	defer timer.Stop()
	select {
	case <-graceCtx.Done():
		return
	case <-timer.C:
	}
	if h.sandboxEnsureState.isActive(session.UUID) {
		return
	}
	h.scheduleSandboxQuiesceIfIdle(context.Background(), db.SandboxToolCallScope{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		CodeSessionID:    session.ExternalID,
	})
}

func sandboxLeaseFresh(sandbox db.EnvironmentSandbox, now time.Time, timeout time.Duration) bool {
	if sandbox.State != "running" || sandbox.LeaseExpiresAt == nil || timeout <= 0 {
		return false
	}
	return sandbox.LeaseExpiresAt.Sub(now) > timeout-sandboxRenewalWindow(timeout)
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
	now := time.Now()
	leaseExp := now.UTC().Add(h.cfg.E2B.SandboxTimeout)
	var renewErr error
	renewed := false
	fresh := sandboxLeaseFresh(sandbox, now, h.cfg.E2B.SandboxTimeout)
	if fresh && sandbox.ProviderSandboxID != nil && *sandbox.ProviderSandboxID != "" {
		h.sandboxRenewals.record(*sandbox.ProviderSandboxID, sandbox.LeaseExpiresAt.Add(-h.cfg.E2B.SandboxTimeout), sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
	}
	if !fresh && sandbox.ProviderSandboxID != nil && !h.sandboxRenewals.fresh(*sandbox.ProviderSandboxID, now, sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout)) {
		if h.sandboxTimeoutExtender != nil && *sandbox.ProviderSandboxID != "" {
			if err := h.sandboxTimeoutExtender.SetTimeout(extendCtx, *sandbox.ProviderSandboxID, h.cfg.E2B.SandboxTimeout); err != nil {
				renewErr = err
				h.logger.WarnContext(extendCtx, "extend sandbox lease for tool call", "code_session_id", scope.CodeSessionID, "sandbox_id", sandbox.ExternalID, "error", err)
			} else {
				h.sandboxRenewals.record(*sandbox.ProviderSandboxID, time.Now(), sandboxRenewalWindow(h.cfg.E2B.SandboxTimeout))
				renewed = true
			}
		}
	}
	if renewErr != nil {
		return
	}
	if !renewed && sandbox.State == "running" && sandbox.PhaseState == db.SandboxPhaseToolExecuting {
		return
	}
	transition := db.SandboxPhaseTransition{
		OrganizationUUID: sandbox.OrganizationUUID,
		WorkspaceUUID:    sandbox.WorkspaceUUID,
		SandboxUUID:      sandbox.UUID,
		NextState:        "running",
		NextPhase:        db.SandboxPhaseToolExecuting,
	}
	if renewed {
		transition.LeaseExpiresAt = &leaseExp
		transition.IncrementLease = true
	}
	_, _, _ = h.db.TransitionSandboxPhase(extendCtx, transition)
}

func (h *Handler) notifySandboxToolCallReady(sandboxUUID string) bool {
	if sandboxUUID == "" || h.service.sandboxProvisioner == nil {
		return false
	}
	if localNotifier, ok := h.service.sandboxProvisioner.(interface{ NotifySandboxToolCallReadyLocalFirst(string) bool }); ok {
		return localNotifier.NotifySandboxToolCallReadyLocalFirst(sandboxUUID)
	}
	if notifier, ok := h.service.sandboxProvisioner.(interface{ NotifySandboxToolCallReady(string) }); ok {
		notifier.NotifySandboxToolCallReady(sandboxUUID)
	}
	return false
}

func (h *Handler) scheduleDelayedToolCallReadyTouch(scope db.SandboxToolCallScope) {
	if h.db == nil || scope.SandboxUUID == "" {
		return
	}
	go func() {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		touchCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.db.TouchSandboxToolCallReady(touchCtx, scope)
	}()
}

func (h *Handler) scheduleSandboxQuiesceIfIdle(ctx context.Context, scope db.SandboxToolCallScope) {
	if h.db == nil || h.service.sandboxProvisioner == nil || scope.CodeSessionID == "" {
		return
	}
	fastQuiescer, hasFastQuiescer := h.service.sandboxProvisioner.(interface {
		QuiesceRunningSandbox(context.Context, db.CodeSession, db.EnvironmentSandbox) error
	})
	immediatePause := hasFastQuiescer && h.cfg.SandboxLifecycle.IdlePauseEnabled && h.cfg.SandboxLifecycle.IdlePauseGrace == 0
	if immediatePause {
		go func(target db.SandboxToolCallScope) {
			timeout := max(h.cfg.E2B.RequestTimeout*2, 60*time.Second)
			quiesceCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			session, found, err := h.db.GetScopedCodeSession(quiesceCtx, target.OrganizationUUID, target.WorkspaceUUID, target.CodeSessionID)
			if err != nil || !found || !usesBrainClaimTransport(session) {
				return
			}
			sandbox, sbErr := h.db.GetResumableEnvironmentSandboxForCodeSession(quiesceCtx, session.ExternalID)
			if sbErr != nil || sandbox.State != "running" || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
				return
			}
			if quiesceErr := fastQuiescer.QuiesceRunningSandbox(quiesceCtx, session, sandbox); quiesceErr != nil {
				h.logger.WarnContext(quiesceCtx, "quiesce idle session sandbox", "code_session_id", session.ExternalID, "error", quiesceErr)
			}
		}(scope)
		return
	}
	session, found, err := h.db.GetScopedCodeSession(ctx, scope.OrganizationUUID, scope.WorkspaceUUID, scope.CodeSessionID)
	if err != nil || !found || !usesBrainClaimTransport(session) {
		return
	}
	active, err := h.db.CountActiveSandboxToolCalls(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID)
	if err != nil || active > 0 {
		return
	}
	if sandbox, sbErr := h.db.GetResumableEnvironmentSandboxForCodeSession(ctx, session.ExternalID); sbErr == nil && sandbox.State == "running" {
		_, _, _ = h.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID,
			WorkspaceUUID:    sandbox.WorkspaceUUID,
			SandboxUUID:      sandbox.UUID,
			NextState:        "running",
			NextPhase:        db.SandboxPhaseIdleRunning,
		})
	}
	go func(code db.CodeSession) {
		timeout := max(h.cfg.E2B.RequestTimeout*2, 60*time.Second)
		quiesceCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if quiesceErr := h.service.sandboxProvisioner.QuiesceSessionSandbox(quiesceCtx, code); quiesceErr != nil {
			h.logger.WarnContext(quiesceCtx, "quiesce idle session sandbox", "code_session_id", code.ExternalID, "error", quiesceErr)
		}
	}(session)
}
