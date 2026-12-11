package environments

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	sandboxProvisionLeaseDuration = 30 * time.Second
	sandboxProvisionLeaseRenew    = 10 * time.Second
	sandboxProvisionMinBudget     = 30 * time.Second
	sandboxProvisionMaxErrorLen   = 240
)

type SandboxProvisionHook interface {
	OnSandboxProvisionReady(ctx context.Context, codeSessionUUID string, generation int64)
	OnSandboxProvisionFailed(ctx context.Context, sessionUUID, codeSessionUUID string, generation int64, reason string)
}

type SandboxProvisionControlWatchFunc func(ctx context.Context, sessionUUID string, logger *slog.Logger) (bind func(cancel context.CancelFunc) bool, closeFn func(), err error)

type SandboxProvisionWorker struct {
	workerUUID   string
	database     *db.DB
	runner       *Runner
	hook         SandboxProvisionHook
	watchControl SandboxProvisionControlWatchFunc
	logger       *slog.Logger
}

func NewSandboxProvisionWorker(
	workerUUID string,
	database *db.DB,
	runner *Runner,
	hook SandboxProvisionHook,
	watchControl SandboxProvisionControlWatchFunc,
	logger *slog.Logger,
) *SandboxProvisionWorker {
	return &SandboxProvisionWorker{
		workerUUID:   workerUUID,
		database:     database,
		runner:       runner,
		hook:         hook,
		watchControl: watchControl,
		logger:       logging.LoggerOrDefault(logger),
	}
}

func (w *SandboxProvisionWorker) SetHook(hook SandboxProvisionHook) {
	if w == nil {
		return
	}
	w.hook = hook
}

func (w *SandboxProvisionWorker) Handle(ctx context.Context, req db.HarnessSandboxProvision, ackNow func()) {
	if w == nil || w.database == nil || w.runner == nil {
		return
	}
	bindControl := func(context.CancelFunc) bool { return false }
	closeControl := func() {}
	if w.watchControl != nil {
		bind, closeFn, err := w.watchControl(ctx, req.SessionUUID, w.logger)
		if err != nil {
			w.logger.WarnContext(ctx, "sandbox provision control watch failed", "session_uuid", req.SessionUUID, "error", err)
		} else {
			if bind != nil {
				bindControl = bind
			}
			if closeFn != nil {
				closeControl = closeFn
			}
		}
	}
	defer closeControl()

	claim, err := w.database.ClaimHarnessSandboxProvision(
		ctx, req.SessionUUID, req.CodeSessionUUID, req.Generation, req.Attempt, w.workerUUID, sandboxProvisionLeaseDuration,
	)
	if err != nil {
		w.logger.WarnContext(ctx, "claim harness sandbox provision failed",
			"session_uuid", req.SessionUUID, "code_session_uuid", req.CodeSessionUUID,
			"generation", req.Generation, "attempt", req.Attempt, "error", err)
		return
	}
	switch claim.Outcome {
	case db.HarnessSandboxProvisionClaimIgnored:
		ackNow()
		return
	case db.HarnessSandboxProvisionClaimAlreadyReady:
		ackNow()
		if w.hook != nil {
			w.hook.OnSandboxProvisionReady(ctx, claim.Provision.CodeSessionUUID, claim.Provision.Generation)
		}
		return
	case db.HarnessSandboxProvisionClaimFailed:
		ackNow()
		if w.hook != nil {
			w.hook.OnSandboxProvisionFailed(ctx, claim.Provision.SessionUUID, claim.Provision.CodeSessionUUID, claim.Provision.Generation, claim.Provision.LastError)
		}
		return
	case db.HarnessSandboxProvisionClaimClaimed:
		ackNow()
	default:
		return
	}

	w.executeClaimedAttempt(ctx, claim, bindControl)
}

func (w *SandboxProvisionWorker) executeClaimedAttempt(
	ctx context.Context,
	claim db.HarnessSandboxProvisionClaim,
	bindControl func(context.CancelFunc) bool,
) {
	attemptCtx, cancelAttempt := context.WithDeadline(ctx, claim.Provision.DeadlineAt)
	defer cancelAttempt()
	if bindControl(cancelAttempt) {
		return
	}

	stopLease := w.startLeaseRenewer(attemptCtx, claim.Provision, cancelAttempt)
	sandboxUUID, providerSandboxID, alreadyRunning, err := w.runner.ProvisionSessionSandboxForAttempt(
		attemptCtx, claim.CodeSession, claim.Provision, w.workerUUID,
	)
	stopLease()

	if err == nil {
		w.completeClaimedAttempt(ctx, claim, sandboxUUID, providerSandboxID, alreadyRunning)
		return
	}
	if ctx.Err() != nil {
		return
	}

	retryable, safeReason := classifySandboxProvisionError(err)
	delay := sandboxProvisionBackoff(claim.Provision.Attempt)
	outcome, failErr := w.database.ScheduleHarnessSandboxProvisionRetryOrFail(
		context.WithoutCancel(ctx),
		claim.Provision.UUID,
		claim.Provision.SessionUUID,
		claim.Provision.CodeSessionUUID,
		claim.Provision.Generation,
		claim.Provision.Attempt,
		w.workerUUID,
		retryable,
		delay,
		sandboxProvisionMinBudget,
		safeReason,
	)
	if failErr != nil {
		w.logger.WarnContext(ctx, "record harness sandbox provision failure failed",
			"session_uuid", claim.Provision.SessionUUID, "code_session_uuid", claim.Provision.CodeSessionUUID,
			"generation", claim.Provision.Generation, "attempt", claim.Provision.Attempt, "error", failErr)
		return
	}
	if outcome.Outcome == db.HarnessSandboxProvisionOutcomeFailed && w.hook != nil {
		w.hook.OnSandboxProvisionFailed(context.WithoutCancel(ctx), outcome.Provision.SessionUUID, outcome.Provision.CodeSessionUUID, outcome.Provision.Generation, outcome.Provision.LastError)
	}
}

func (w *SandboxProvisionWorker) completeClaimedAttempt(
	ctx context.Context,
	claim db.HarnessSandboxProvisionClaim,
	sandboxUUID string,
	providerSandboxID string,
	alreadyRunning bool,
) {
	var completed bool
	var err error
	if alreadyRunning {
		completed, _, err = w.database.CompleteHarnessSandboxProvisionAlreadyRunning(
			ctx, claim.Provision.UUID, claim.Provision.SessionUUID, claim.Provision.CodeSessionUUID,
			claim.Provision.Generation, claim.Provision.Attempt, w.workerUUID,
		)
	} else {
		completed, _, err = w.database.CompleteHarnessSandboxProvision(
			ctx, claim.Provision.UUID, claim.Provision.SessionUUID, claim.Provision.CodeSessionUUID,
			claim.CodeSession.WorkspaceUUID, claim.Provision.Generation, claim.Provision.Attempt,
			w.workerUUID, sandboxUUID, providerSandboxID,
		)
	}
	if err != nil {
		w.logger.WarnContext(ctx, "complete harness sandbox provision failed",
			"session_uuid", claim.Provision.SessionUUID, "code_session_uuid", claim.Provision.CodeSessionUUID,
			"generation", claim.Provision.Generation, "attempt", claim.Provision.Attempt, "error", err)
		return
	}
	if !completed {
		if !alreadyRunning && sandboxUUID != "" {
			_ = w.runner.RetireProvisionSandbox(context.WithoutCancel(ctx), claim.CodeSession.WorkspaceUUID, sandboxUUID, providerSandboxID, "provision completion cas rejected")
		}
		return
	}
	if w.hook != nil {
		w.hook.OnSandboxProvisionReady(ctx, claim.Provision.CodeSessionUUID, claim.Provision.Generation)
	}
}

func (w *SandboxProvisionWorker) startLeaseRenewer(
	attemptCtx context.Context,
	provision db.HarnessSandboxProvision,
	cancelAttempt context.CancelFunc,
) func() {
	renewCtx, stop := context.WithCancel(attemptCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(sandboxProvisionLeaseRenew)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				ok, err := w.database.RenewHarnessSandboxProvisionLease(
					renewCtx, provision.UUID, provision.Generation, provision.Attempt, w.workerUUID, sandboxProvisionLeaseDuration,
				)
				if renewCtx.Err() != nil {
					return
				}
				if err == nil && !ok {
					cancelAttempt()
					return
				}
			}
		}
	}()
	return func() {
		stop()
		<-done
	}
}

func sandboxProvisionBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return 2 * time.Second
	}
	return 8 * time.Second
}

func classifySandboxProvisionError(err error) (bool, string) {
	if err == nil {
		return false, ""
	}
	safe := sanitizeProvisionErrorMessage(err.Error())
	if isPermanentSandboxProvisionError(err, safe) {
		return false, safe
	}
	return true, safe
}

func isPermanentSandboxProvisionError(err error, msg string) bool {
	if errors.Is(err, db.ErrNotFound) ||
		errors.Is(err, db.ErrInvalidState) ||
		errors.Is(err, errEnvironmentTemplateNotReady) ||
		errors.Is(err, errGitResourcesRequireMITM) ||
		errors.Is(err, errMemorySnapshotInvalid) {
		return true
	}
	if strings.Contains(msg, "provision environment packages: status=failed") && !strings.Contains(msg, "category=network") {
		return true
	}
	if strings.Contains(msg, "decode environment config") ||
		strings.Contains(msg, "encode packages manifest") ||
		strings.Contains(msg, "e2b.api_key is required") ||
		strings.Contains(msg, "400 Bad Request") ||
		strings.Contains(msg, "401 Unauthorized") ||
		strings.Contains(msg, "403 Forbidden") {
		return true
	}
	return false
}

func sanitizeProvisionErrorMessage(raw string) string {
	cleaned := strings.ReplaceAll(raw, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	if cleaned == "" {
		return "sandbox provisioning failed"
	}
	if len(cleaned) > sandboxProvisionMaxErrorLen {
		return cleaned[:sandboxProvisionMaxErrorLen]
	}
	return cleaned
}
