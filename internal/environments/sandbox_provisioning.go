package environments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

func (r *Runner) startExternalWorker(ctx context.Context, run *runnerRun, env db.Environment, work *db.EnvironmentWork) error {
	preparation, err := r.prepareManagedAgentLaunch(ctx, env, work, nil)
	if err != nil {
		return err
	}
	run.markRecovered(isRecoveryLaunch(preparation))
	ctx = run.begin(ctx, "code_session")
	launch, err := r.createManagedAgentRuntimeLaunch(ctx, env, *work, *preparation)
	if err != nil {
		return err
	}
	if cloudEnvironment(env) {
		ctx = run.begin(ctx, "mark_running")
		if _, err := r.db.HeartbeatEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, "", 60, formatTime); err != nil {
			return err
		}
	}
	return r.finishManagedAgentRuntime(ctx, run, preparation.Session, *work, launch)
}

func (r *Runner) EnsureSessionSandbox(ctx context.Context, code db.CodeSession) (db.EnvironmentSandbox, time.Time, error) {
	return r.ensureSessionSandbox(ctx, code, runnerTriggerLazyMCP)
}

func (r *Runner) ensureSessionSandbox(ctx context.Context, code db.CodeSession, trigger string) (_ db.EnvironmentSandbox, _ time.Time, err error) {
	startedAt, ensureOutcome := time.Now(), "reused"
	defer func() {
		if err != nil {
			ensureOutcome = telemetry.Outcome(err)
		}
		recordSandboxEnsure(ctx, trigger, ensureOutcome, startedAt)
	}()
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	work, err := r.db.GetLatestEnvironmentWorkForSession(ctx, code.WorkspaceUUID, code.EnvironmentExternalID, code.SessionUUID)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	if work.OrganizationUUID != code.OrganizationUUID || work.State != "active" {
		return db.EnvironmentSandbox{}, time.Time{}, db.ErrInvalidState
	}
	if sandbox, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID); err == nil && sandbox.ProviderSandboxID != nil {
		if timeoutAt, fresh := freshRunningSandboxLease(sandbox, time.Now(), r.sandboxTimeout()); fresh {
			return sandbox, timeoutAt, nil
		}
		renewedAt, err := r.renewSessionSandbox(ctx, &sandbox)
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			now, message := time.Now().UTC(), "provider sandbox not found"
			if err := r.db.UpdateEnvironmentSandboxState(ctx, sandbox.WorkspaceUUID, sandbox.ExternalID, "failed", sandbox.ProviderSandboxID, &message, &now); err != nil {
				return db.EnvironmentSandbox{}, time.Time{}, err
			}
		} else if !errors.Is(err, db.ErrSandboxNotRunning) {
			return sandbox, renewedAt, err
		}
	} else if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	env, err := r.db.GetEnvironmentByUUID(ctx, work.WorkspaceUUID, work.EnvironmentUUID)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	resources, err := r.db.ListSessionResources(ctx, work.WorkspaceUUID, work.SessionExternalID)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	launch := managedAgentRuntimeLaunch{CodeSessionUUID: code.UUID, CodeSessionID: code.ExternalID, Recovered: true, PreloadedResources: resources, HasPreloaded: true}
	return provisionSessionSandboxWithRetry(2, func() (db.EnvironmentSandbox, time.Time, bool, error) {
		runCtx, run := startSandboxRun(ctx, work, trigger)
		readySandbox, timeoutAt, created, err := r.createEnvironmentSandboxWithResult(runCtx, run, env, &work, &launch)
		run.end(runCtx, err)
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, false, err
		}
		ensureOutcome = "joined"
		if created {
			ensureOutcome = "created"
			if readySandbox.State == "running" && readySandbox.ProviderSandboxID != nil {
				return readySandbox, timeoutAt, false, nil
			}
		}
		return r.waitForProvisionedSandbox(ctx, work, created)
	})
}

func provisionSessionSandboxWithRetry(maxAttempts int, attempt func() (db.EnvironmentSandbox, time.Time, bool, error)) (db.EnvironmentSandbox, time.Time, error) {
	for range maxAttempts {
		sandbox, renewedAt, recreate, err := attempt()
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, err
		}
		if recreate {
			continue
		}
		return sandbox, renewedAt, nil
	}
	return db.EnvironmentSandbox{}, time.Time{}, db.ErrInvalidState
}

func isRecoverableStopReason(reason *string) bool {
	return reason != nil && *reason == "pause_failed"
}

func (r *Runner) waitForProvisionedSandbox(ctx context.Context, work db.EnvironmentWork, created bool) (db.EnvironmentSandbox, time.Time, bool, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var stoppingSince time.Time
	for {
		sandbox, found, err := r.db.GetPendingEnvironmentSandboxForWork(ctx, work)
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, false, err
		}
		if !found {
			if !stoppingSince.IsZero() || !created {
				return db.EnvironmentSandbox{}, time.Time{}, true, nil
			}
			return db.EnvironmentSandbox{}, time.Time{}, false, db.ErrInvalidState
		}
		if sandbox.State == "stopping" {
			if isRecoverableStopReason(sandbox.StopReason) {
				if stoppingSince.IsZero() {
					stoppingSince = time.Now()
				}
				if time.Since(stoppingSince) <= max(r.cfg.E2B.RequestTimeout*2, 70*time.Second) {
					select {
					case <-ctx.Done():
						return db.EnvironmentSandbox{}, time.Time{}, false, ctx.Err()
					case <-ticker.C:
						continue
					}
				}
			}
			return db.EnvironmentSandbox{}, time.Time{}, false, db.ErrInvalidState
		}
		if sandbox.ProviderSandboxID != nil && (sandbox.State == "running" || sandbox.State == "paused") {
			if sandbox.State == "running" && created {
				timeoutAt := time.Now()
				if sandbox.LeaseExpiresAt != nil {
					timeoutAt = sandbox.LeaseExpiresAt.Add(-r.sandboxTimeout())
				} else if !sandbox.PhaseStartedAt.IsZero() {
					timeoutAt = sandbox.PhaseStartedAt
				}
				return sandbox, timeoutAt, false, nil
			}
			if timeoutAt, fresh := freshRunningSandboxLease(sandbox, time.Now(), r.sandboxTimeout()); fresh {
				return sandbox, timeoutAt, false, nil
			}
			renewedAt, err := r.renewSessionSandbox(ctx, &sandbox)
			return classifyProvisionedSandboxRenewResult(sandbox, renewedAt, err)
		}
		if sandbox.CreatedAt.Add(sandboxPreparationMaxAge).Before(time.Now()) {
			providerID := ""
			if sandbox.ProviderSandboxID != nil {
				providerID = *sandbox.ProviderSandboxID
			}
			r.failCreatedSandbox(ctx, sandbox, &work, providerID, fmt.Errorf("sandbox preparation expired: %w", context.DeadlineExceeded))
			return db.EnvironmentSandbox{}, time.Time{}, false, db.ErrInvalidState
		}
		select {
		case <-ctx.Done():
			return db.EnvironmentSandbox{}, time.Time{}, false, ctx.Err()
		case <-ticker.C:
		}
	}
}

func classifyProvisionedSandboxRenewResult(sandbox db.EnvironmentSandbox, renewedAt time.Time, err error) (db.EnvironmentSandbox, time.Time, bool, error) {
	if errors.Is(err, db.ErrSandboxNotRunning) {
		return db.EnvironmentSandbox{}, time.Time{}, true, nil
	}
	return sandbox, renewedAt, false, err
}

func freshRunningSandboxLease(sandbox db.EnvironmentSandbox, now time.Time, ttl time.Duration) (time.Time, bool) {
	if sandbox.State != "running" || sandbox.PausePending || sandbox.LeaseExpiresAt == nil || ttl <= 0 {
		return time.Time{}, false
	}
	if sandbox.LeaseExpiresAt.Sub(now) <= ttl-ttl/3 {
		return time.Time{}, false
	}
	return sandbox.LeaseExpiresAt.Add(-ttl), true
}

func (r *Runner) renewSessionSandbox(ctx context.Context, sandbox *db.EnvironmentSandbox) (time.Time, error) {
	ttl := r.sandboxTimeout()
	renewedAt, err := sandboxruntime.RenewLease(ctx, r.db, r.provider, *sandbox, ttl, db.SandboxPhaseIdleRunning)
	if err != nil {
		return time.Time{}, err
	}
	expires := renewedAt.UTC().Add(ttl)
	sandbox.State, sandbox.PhaseState = "running", db.SandboxPhaseIdleRunning
	sandbox.LeaseExpiresAt, sandbox.PausePending = &expires, false
	return renewedAt, nil
}

type brainSandboxManagerPayload struct {
	Auth           []AuthConfig `json:"auth"`
	StartupContext struct {
		APIBaseURL           string            `json:"api_base_url"`
		EnvironmentVariables map[string]string `json:"environment_variables,omitempty"`
		UseCodeSessions      bool              `json:"use_code_sessions"`
		SessionID            string            `json:"session_id"`
		Sources              []json.RawMessage `json:"sources"`
	} `json:"startup_context"`
	Environment struct {
		Type string `json:"environment_type"`
		CWD  string `json:"cwd"`
	} `json:"environment"`
}

func brainUpstreamProxyEnabled(cfg config.Config, envConfig json.RawMessage, placeholders map[string]string, sources []json.RawMessage) bool {
	if cfg.EnvironmentRunner.AgentMode != "brain" || !cfg.CodeSession.UpstreamProxyDisableSSRFProtection || len(placeholders) > 0 || len(sources) > 0 {
		return true
	}
	netCfg, err := networkpolicy.ParseConfig(envConfig)
	return err != nil || netCfg.Type != networkpolicy.TypeUnrestricted
}

func brainSandboxManagerCommandWithOptions(codeSessionID, workDir string, cfg config.Config, configured, placeholders map[string]string, ingressToken string, sources []json.RawMessage, enableUpstreamProxy bool) (environmentManagerCommand, error) {
	request := brainSandboxManagerPayload{}
	if sources == nil {
		sources = []json.RawMessage{}
	}
	request.StartupContext.Sources = sources
	request.StartupContext.APIBaseURL = codeSessionSandboxAPIBaseURL(cfg)
	request.StartupContext.EnvironmentVariables = sandboxEnvironmentVariables(configured, placeholders)
	request.StartupContext.EnvironmentVariables["CLAUDE_CODE_REMOTE"] = "true"
	if enableUpstreamProxy {
		request.StartupContext.EnvironmentVariables["CCR_UPSTREAM_PROXY_ENABLED"] = "1"
	}
	request.StartupContext.UseCodeSessions = true
	request.StartupContext.SessionID = codeSessionID
	request.Auth = []AuthConfig{{Type: "session_ingress", Token: ingressToken}}
	request.Environment.Type = "anthropic"
	request.Environment.CWD = workDir
	payload, err := json.Marshal(request)
	if err != nil {
		return environmentManagerCommand{}, err
	}
	return environmentManagerCommand{Payload: payload}, nil
}
