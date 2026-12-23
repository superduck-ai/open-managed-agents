package environments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

func (r *Runner) InitializeCloudHarnessSession(ctx context.Context, env db.Environment, session db.Session) error {
	runCtx, run := startSessionSandboxRun(ctx, session, env, runnerTriggerSyncCreate)
	err := r.initializeCloudHarnessSessionRun(runCtx, run, env, session)
	run.end(runCtx, err)
	return err
}

type activeCloudHarnessCreator interface {
	CreateActiveCloudHarnessCodeSession(
		context.Context,
		codesessions.ManagedAgentCreateInput,
		func(codeSessionID, publicSessionID, sdkURLPath string) (json.RawMessage, error),
	) (codesessions.ManagedAgentCreateResult, error)
}

func (r *Runner) initializeCloudHarnessSessionRun(ctx context.Context, run *runnerRun, env db.Environment, session db.Session) error {
	preparation, err := r.prepareNewCloudHarnessLaunch(ctx, env, session)
	if err != nil {
		return err
	}
	run.markRecovered(false)
	ctx = run.begin(ctx, "code_session")
	if creator, ok := r.codeSessions.(activeCloudHarnessCreator); ok && session.Status == "idle" {
		_, err := creator.CreateActiveCloudHarnessCodeSession(ctx, codesessions.ManagedAgentCreateInput{
			Session:                    preparation.Session,
			Environment:                env,
			Model:                      modelIDFromAgentSnapshot(preparation.Session.AgentSnapshot),
			Title:                      preparation.Title,
			WorkDir:                    preparation.WorkDir,
			PermissionMode:             "bypassPermissions",
			DangerouslySkipPermissions: true,
			Config:                     preparation.SessionConfig,
		}, func(codeSessionID, publicSessionID, sdkURLPath string) (json.RawMessage, error) {
			return managedAgentRuntimeMetadataPatch(managedAgentRuntimeLaunch{
				CodeSessionID:   codeSessionID,
				PublicSessionID: publicSessionID,
				SDKURLPath:      sdkURLPath,
			})
		})
		return err
	}
	launch, err := r.createManagedAgentRuntimeLaunch(ctx, env, db.EnvironmentWork{}, *preparation)
	if err != nil {
		return err
	}
	ctx = run.begin(ctx, "publish_runtime")
	metadataPatch, err := managedAgentRuntimeMetadataPatch(launch)
	if err != nil {
		return err
	}
	if err := r.db.BindManagedAgentSessionMetadata(ctx, preparation.Session, metadataPatch); err != nil {
		r.terminateFailedManagedAgentRuntime(db.EnvironmentWork{SessionExternalID: preparation.Session.ExternalID}, preparation.Session, launch, err)
		return err
	}
	return nil
}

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
	if cloudEnvironment(env) && r.cfg.EnvironmentRunner.BrainSandboxPrewarm && preparation.Session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		ctx = run.begin(ctx, "sandbox_prewarm")
		code, found, loadErr := r.db.GetCodeSession(ctx, launch.CodeSessionID)
		if loadErr != nil {
			return loadErr
		}
		if !found {
			return db.ErrNotFound
		}
		if _, _, err := r.ensureSessionSandbox(ctx, code, runnerTriggerPrewarm); err != nil {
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
		if err := r.db.UpdateEnvironmentSandboxState(ctx, sandbox.WorkspaceUUID, sandbox.ExternalID, "failed", sandbox.ProviderSandboxID, &message, &now); err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, err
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
	resolved, err := resolveManagedAgentRuntimeResources(resources)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	manager, err := brainSandboxManagerCommand(code.ExternalID, code.WorkDir, r.cfg, nil, "", resolved.sources)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	launch := managedAgentRuntimeLaunch{CodeSessionID: code.ExternalID, Recovered: true, Manager: manager}
	runCtx, run := startSandboxRun(ctx, work, trigger)
	created, err := r.createEnvironmentSandbox(runCtx, run, env, &work, &launch)
	run.end(runCtx, err)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, err
	}
	ensureOutcome = "joined"
	if created {
		ensureOutcome = "created"
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		sandbox, found, err := r.db.GetPendingEnvironmentSandboxForWork(ctx, work)
		if err != nil {
			return db.EnvironmentSandbox{}, time.Time{}, err
		}
		if !found || sandbox.State == "stopping" {
			return db.EnvironmentSandbox{}, time.Time{}, db.ErrInvalidState
		}
		if sandbox.State == "running" && sandbox.ProviderSandboxID != nil {
			if created {
				return sandbox, sandbox.CreatedAt, nil
			}
			renewedAt, err := r.renewSessionSandbox(ctx, sandbox)
			return sandbox, renewedAt, err
		}
		if sandbox.CreatedAt.Add(sandboxPreparationMaxAge).Before(time.Now()) {
			providerID := ""
			if sandbox.ProviderSandboxID != nil {
				providerID = *sandbox.ProviderSandboxID
			}
			r.failCreatedSandbox(ctx, sandbox, &work, providerID, fmt.Errorf("sandbox preparation expired: %w", context.DeadlineExceeded))
			return db.EnvironmentSandbox{}, time.Time{}, db.ErrInvalidState
		}
		select {
		case <-ctx.Done():
			return db.EnvironmentSandbox{}, time.Time{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *Runner) renewSessionSandbox(ctx context.Context, sandbox db.EnvironmentSandbox) (time.Time, error) {
	timeout := r.cfg.E2B.SandboxTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	renewedAt := time.Now()
	return renewedAt, r.provider.SetTimeout(ctx, *sandbox.ProviderSandboxID, timeout)
}

func (r *Runner) RetireProvisionSandbox(ctx context.Context, workspaceUUID, sandboxUUID, providerSandboxID, reason string) error {
	if r == nil || r.db == nil {
		return nil
	}
	if sandboxUUID != "" {
		persistedID, retired, err := r.db.RetireStaleCreatingSandbox(context.WithoutCancel(ctx), workspaceUUID, sandboxUUID, reason)
		if err != nil {
			return err
		}
		if !retired {
			return nil
		}
		if persistedID != "" {
			providerSandboxID = persistedID
		}
	}
	if strings.TrimSpace(providerSandboxID) == "" || r.provider == nil {
		return nil
	}
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return r.provider.Kill(killCtx, providerSandboxID)
}

func (r *Runner) ProvisionSessionSandboxForAttempt(
	ctx context.Context,
	code db.CodeSession,
	provision db.HarnessSandboxProvision,
	workerUUID string,
) (string, string, bool, error) {
	startedAt := time.Now()
	ensureOutcome := "created"
	var err error
	defer func() {
		if err != nil {
			ensureOutcome = telemetry.Outcome(err)
		}
		recordSandboxEnsure(ctx, runnerTriggerLazyMCP, ensureOutcome, startedAt)
	}()

	attemptBudget := 150 * time.Second
	if remaining := time.Until(provision.DeadlineAt); remaining < attemptBudget {
		attemptBudget = remaining
	}
	if attemptBudget <= 0 {
		err = context.DeadlineExceeded
		return "", "", false, err
	}
	ctx, cancel := context.WithTimeout(ctx, attemptBudget)
	defer cancel()

	if provision.SandboxUUID != nil && *provision.SandboxUUID != "" {
		if retireErr := r.RetireProvisionSandbox(ctx, code.WorkspaceUUID, *provision.SandboxUUID, "", "previous provision attempt retired"); retireErr != nil {
			err = retireErr
			return "", "", false, err
		}
	}

	session, found, err := r.db.GetSessionByUUID(ctx, code.WorkspaceUUID, code.SessionUUID)
	if err != nil {
		return "", "", false, err
	}
	if !found || session.OrganizationUUID != code.OrganizationUUID || session.ArchivedAt != nil || session.DeletedAt != nil || session.Status == "terminated" || session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime {
		err = db.ErrInvalidState
		return "", "", false, err
	}

	inputs, err := r.prepareCloudHarnessSandboxInputs(ctx, session, code)
	if err != nil {
		return "", "", false, err
	}
	runCtx, run := startSessionSandboxRun(ctx, inputs.session, inputs.env, runnerTriggerLazyMCP)
	defer func() {
		run.end(runCtx, err)
	}()
	run.markRecovered(isRecoveryLaunch(inputs.preparation))

	sandboxID, err := ids.New("envsbx_")
	if err != nil {
		return "", "", false, err
	}

	record, bound, err := r.db.BindCreatingSandboxToProvision(
		runCtx,
		provision.UUID,
		provision.SessionUUID,
		provision.CodeSessionUUID,
		provision.Generation,
		provision.Attempt,
		workerUUID,
		newCloudHarnessEnvironmentSandbox(sandboxID, inputs.session, inputs.code, inputs.env, inputs.resolution.Template, inputs.metadata),
	)
	if err != nil {
		return "", "", false, err
	}
	if !bound {
		if record.State == "running" && record.ProviderSandboxID != nil {
			ensureOutcome = "reused"
			return record.UUID, *record.ProviderSandboxID, true, nil
		}
		err = db.ErrInvalidState
		return "", "", false, err
	}

	providerSandboxID, err := r.executeAttemptSandboxSetup(runCtx, run, inputs.env, record, provision, workerUUID, inputs.resolution, inputs.preinstalled, inputs.preparation, managedAgentRuntimeLaunch{
		CodeSessionID: code.ExternalID,
		Recovered:     true,
		Manager:       inputs.manager,
	})
	if err != nil {
		_ = r.RetireProvisionSandbox(context.WithoutCancel(runCtx), record.WorkspaceUUID, record.UUID, providerSandboxID, err.Error())
		return "", "", false, err
	}
	return record.UUID, providerSandboxID, false, nil
}

type cloudHarnessSandboxInputs struct {
	session      db.Session
	code         db.CodeSession
	env          db.Environment
	metadata     json.RawMessage
	resolution   e2bruntime.Resolution
	preinstalled bool
	preparation  *managedAgentLaunchPreparation
	manager      environmentManagerCommand
}

func newCloudHarnessEnvironmentSandbox(
	sandboxID string,
	session db.Session,
	code db.CodeSession,
	env db.Environment,
	template string,
	metadata json.RawMessage,
) db.EnvironmentSandbox {
	return db.EnvironmentSandbox{
		UUID:                  uuid.NewV4().String(),
		ExternalID:            sandboxID,
		OrganizationUUID:      session.OrganizationUUID,
		WorkspaceUUID:         session.WorkspaceUUID,
		EnvironmentUUID:       env.UUID,
		EnvironmentExternalID: env.ExternalID,
		SessionUUID:           &session.UUID,
		CodeSessionUUID:       &code.UUID,
		Provider:              "e2b",
		Template:              template,
		State:                 "creating",
		Metadata:              metadata,
		CreatedAt:             time.Now().UTC(),
	}
}

func (r *Runner) prepareCloudHarnessSandboxInputs(ctx context.Context, session db.Session, code db.CodeSession) (cloudHarnessSandboxInputs, error) {
	env, err := r.db.GetEnvironmentByUUID(ctx, session.WorkspaceUUID, session.EnvironmentUUID)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	resources, err := r.db.ListSessionResources(ctx, session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	resolved, err := resolveManagedAgentRuntimeResources(resources)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	manager, err := brainSandboxManagerCommand(code.ExternalID, code.WorkDir, r.cfg, nil, "", resolved.sources)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	sandboxMetadata, err := r.buildManagedAgentNetworkMetadata(ctx, env, &session, json.RawMessage(`{}`))
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	syntheticWork := &db.EnvironmentWork{Metadata: sandboxMetadata}
	resolution, choice, err := r.resolveEnvironmentSandbox(env, syntheticWork)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	preparation, err := r.prepareManagedAgentLaunchForSession(ctx, env, session)
	if err != nil {
		return cloudHarnessSandboxInputs{}, err
	}
	return cloudHarnessSandboxInputs{
		session:      session,
		code:         code,
		env:          env,
		metadata:     sandboxMetadata,
		resolution:   resolution,
		preinstalled: choice.source != templateSourceDefault,
		preparation:  preparation,
		manager:      manager,
	}, nil
}

func (r *Runner) executeAttemptSandboxSetup(
	ctx context.Context,
	run *runnerRun,
	env db.Environment,
	record db.EnvironmentSandbox,
	provision db.HarnessSandboxProvision, workerUUID string,
	resolution e2bruntime.Resolution,
	preinstalled bool,
	preparation *managedAgentLaunchPreparation,
	existingLaunch managedAgentRuntimeLaunch,
) (string, error) {
	syntheticWork := db.EnvironmentWork{
		OrganizationUUID:      record.OrganizationUUID,
		WorkspaceUUID:         record.WorkspaceUUID,
		EnvironmentUUID:       record.EnvironmentUUID,
		EnvironmentExternalID: record.EnvironmentExternalID,
		Metadata:              record.Metadata,
	}
	resolution = resolution.WithProvision(record, provision.UUID)
	sandbox, err := r.provider.Create(run.begin(ctx, "e2b_create"), env, &syntheticWork, resolution)
	if err != nil {
		return "", err
	}
	providerSandboxID := sandbox.ID

	parentCtx := ctx
	if err := r.db.RecordHarnessSandboxCreation(ctx, provision, workerUUID, record.UUID, providerSandboxID); err != nil {
		return providerSandboxID, err
	}
	preparationCtx, stopLease, err := r.maintainSandboxPreparation(ctx, record, nil, providerSandboxID)
	if err != nil {
		return providerSandboxID, err
	}
	defer stopLease()
	runtimeCtx, finishBackground := sandboxPreparationBackgroundContext(parentCtx, preparationCtx)
	defer finishBackground(false)
	ctx = preparationCtx

	if err := r.prepareProvisionSandboxPackages(ctx, run, env, providerSandboxID, preinstalled, preparation != nil); err != nil {
		return providerSandboxID, err
	}
	if preparation != nil {
		rcloneLaunch, err := r.prepareRcloneFilestoreLaunch(run.begin(ctx, "filestore"), preparation.Session, record.UUID, preparation.MemoryMounts)
		if err != nil {
			return providerSandboxID, fmt.Errorf("prepare rclone-filestore launch: %w", err)
		}
		if err := r.startManagedAgentSessionFilesystem(ctx, runtimeCtx, providerSandboxID, rcloneLaunch); err != nil {
			return providerSandboxID, err
		}
		launch, err := r.prepareSandboxRuntimeLaunch(ctx, run, env, syntheticWork, *preparation, &existingLaunch, record.UUID)
		if err != nil {
			return providerSandboxID, fmt.Errorf("create managed-agent runtime launch: %w", err)
		}
		managerCtx := trace.ContextWithSpan(runtimeCtx, trace.SpanFromContext(run.begin(ctx, "manager_start")))
		managerCommand := environmentManagerShellCommand(launch.CodeSessionID, r.cfg)
		if err := r.provider.StartBackgroundCommand(managerCtx, providerSandboxID, managerCommand, launch.Manager.Payload); err != nil {
			return providerSandboxID, r.logManagedAgentRuntimeStageFailure(ctx, "environment_manager_start", errEnvironmentManagerStart, err)
		}
		if err := r.waitForBrainSandboxReady(ctx, run, record); err != nil {
			return providerSandboxID, err
		}
	}
	if err := finishBackground(true); err != nil {
		return providerSandboxID, err
	}
	return providerSandboxID, nil
}

func (r *Runner) prepareProvisionSandboxPackages(
	ctx context.Context,
	run *runnerRun,
	env db.Environment,
	providerSandboxID string,
	preinstalled bool,
	managed bool,
) error {
	manifest, provision, err := buildPackageManifest(env.Config)
	if err != nil {
		return err
	}
	provisionPackages := provision && !preinstalled
	if r.managerArtifacts != nil && (managed || provisionPackages) {
		if err := r.installEnvironmentManager(run.begin(ctx, "manager_install"), providerSandboxID); err != nil {
			return err
		}
	}
	_ = run.begin(ctx, "packages")
	r.persistPackageSources(ctx, providerSandboxID)
	if !provisionPackages {
		return nil
	}
	if strings.TrimSpace(providerSandboxID) == "" {
		return errors.New("provider returned an empty sandbox id for package provisioning")
	}
	return r.provisionPackages(ctx, providerSandboxID, manifest)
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

func brainSandboxManagerCommand(codeSessionID, workDir string, cfg config.Config, placeholders map[string]string, ingressToken string, sources []json.RawMessage) (environmentManagerCommand, error) {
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
	request.StartupContext.EnvironmentVariables["CCR_UPSTREAM_PROXY_ENABLED"] = "1"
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
