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
	preparation, err := r.prepareManagedAgentLaunch(ctx, env, work)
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
	startedAt := time.Now()
	ensureOutcome := "reused"
	defer func() {
		if err != nil {
			ensureOutcome = telemetry.Outcome(err)
		}
		recordSandboxEnsure(ctx, trigger, ensureOutcome, startedAt)
	}()
	r.CancelSessionSandboxQuiesce(code.UUID)
	mu := r.quiesce.lock(code.UUID)
	mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			mu.Unlock()
		}
	}
	defer unlock()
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
		renewedAt, err := r.renewSessionSandbox(ctx, sandbox)
		if !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return sandbox, renewedAt, err
		}
		now := time.Now().UTC()
		message := "provider sandbox not found"
		_ = r.db.MarkPoolSandboxDestroyedByProviderID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, *sandbox.ProviderSandboxID)
		if err := r.db.UpdateEnvironmentSandboxState(ctx, sandbox.WorkspaceUUID, sandbox.ExternalID, "failed", sandbox.ProviderSandboxID, &message, &now); err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, err
		}
	} else if err != nil && !errors.Is(err, db.ErrNotFound) {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	unlock()
	env, err := r.db.GetEnvironmentByUUID(ctx, work.WorkspaceUUID, work.EnvironmentUUID)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	resources, err := r.db.ListSessionResources(ctx, work.WorkspaceUUID, work.SessionExternalID)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	resolved, err := resolveManagedAgentRuntimeResources(resources)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	manager, err := brainSandboxManagerCommand(code.ExternalID, code.WorkDir, r.cfg, nil, "", resolved.sources)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	launch := managedAgentRuntimeLaunch{
		CodeSessionID:      code.ExternalID,
		Recovered:          true,
		Manager:            manager,
		PreloadedResources: resources,
		HasPreloaded:       true,
	}
	for attempt := 0; attempt < 2; attempt++ {
		runCtx, run := startSandboxRun(ctx, work, trigger)
		readySandbox, timeoutAt, created, err := r.createEnvironmentSandboxWithResult(runCtx, run, env, &work, &launch)
		run.end(runCtx, err)
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, err
		}
		ensureOutcome = "joined"
		if created {
			ensureOutcome = "created"
			if readySandbox.State == "running" && readySandbox.ProviderSandboxID != nil {
				return readySandbox, timeoutAt, nil
			}
		}
		sandbox, renewedAt, recreate, err := r.waitForProvisionedSandbox(ctx, work, created)
		if recreate && attempt == 0 {
			continue
		}
		return sandbox, renewedAt, err
	}
	return db.EnvironmentSandbox{}, time.Time{}, db.ErrInvalidState
}

func (r *Runner) waitForProvisionedSandbox(ctx context.Context, work db.EnvironmentWork, created bool) (db.EnvironmentSandbox, time.Time, bool, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var poolReturningSince time.Time
	for {
		sandbox, found, err := r.db.GetPendingEnvironmentSandboxForWork(ctx, work)
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, false, err
		}
		if !found {
			if !poolReturningSince.IsZero() || !created {
				return db.EnvironmentSandbox{}, time.Time{}, true, nil
			}
			return db.EnvironmentSandbox{}, time.Time{}, false, db.ErrInvalidState
		}
		if sandbox.State == "stopping" {
			if sandbox.StopReason != nil && *sandbox.StopReason == "pool_returning" {
				if poolReturningSince.IsZero() {
					poolReturningSince = time.Now()
				}
				if time.Since(poolReturningSince) <= 15*time.Second {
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
		if sandbox.State == "running" && sandbox.ProviderSandboxID != nil {
			if created {
				timeoutAt := time.Now()
				if sandbox.LeaseExpiresAt != nil {
					timeoutAt = sandbox.LeaseExpiresAt.Add(-r.sandboxTimeout())
				} else if !sandbox.PhaseStartedAt.IsZero() {
					timeoutAt = sandbox.PhaseStartedAt
				}
				return sandbox, timeoutAt, false, nil
			}
			renewedAt, err := r.renewSessionSandbox(ctx, sandbox)
			return sandbox, renewedAt, false, err
		}
		if sandbox.State == "paused" && sandbox.ProviderSandboxID != nil {
			renewedAt, err := r.renewSessionSandbox(ctx, sandbox)
			return sandbox, renewedAt, false, err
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

func (r *Runner) renewSessionSandbox(ctx context.Context, sandbox db.EnvironmentSandbox) (time.Time, error) {
	timeout := r.sandboxTimeout()
	renewedAt := time.Now()
	if err := r.provider.SetTimeout(ctx, *sandbox.ProviderSandboxID, timeout); err != nil {
		return time.Time{}, err
	}
	leaseExp := renewedAt.UTC().Add(timeout)
	_, _, _ = r.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
		OrganizationUUID: sandbox.OrganizationUUID,
		WorkspaceUUID:    sandbox.WorkspaceUUID,
		SandboxUUID:      sandbox.UUID,
		NextState:        "running",
		NextPhase:        db.SandboxPhaseToolExecuting,
		LeaseExpiresAt:   &leaseExp,
		IncrementLease:   true,
	})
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
	if cfg.EnvironmentRunner.AgentMode != "brain" {
		return true
	}
	if !cfg.CodeSession.UpstreamProxyDisableSSRFProtection {
		return true
	}
	if len(placeholders) > 0 || len(sources) > 0 {
		return true
	}
	netCfg, err := networkpolicy.ParseConfig(envConfig)
	if err != nil || netCfg.Type != networkpolicy.TypeUnrestricted {
		return true
	}
	return false
}

func brainSandboxManagerCommand(codeSessionID, workDir string, cfg config.Config, placeholders map[string]string, ingressToken string, sources []json.RawMessage) (environmentManagerCommand, error) {
	return brainSandboxManagerCommandWithOptions(codeSessionID, workDir, cfg, placeholders, ingressToken, sources, true)
}

func brainSandboxManagerCommandWithOptions(codeSessionID, workDir string, cfg config.Config, placeholders map[string]string, ingressToken string, sources []json.RawMessage, enableUpstreamProxy bool) (environmentManagerCommand, error) {
	request := brainSandboxManagerPayload{}
	request.StartupContext.Sources = sources
	if request.StartupContext.Sources == nil {
		request.StartupContext.Sources = []json.RawMessage{}
	}
	request.StartupContext.APIBaseURL = codeSessionSandboxAPIBaseURL(cfg)
	request.StartupContext.EnvironmentVariables = make(map[string]string, len(placeholders)+2)
	for key, value := range placeholders {
		request.StartupContext.EnvironmentVariables[key] = value
	}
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
