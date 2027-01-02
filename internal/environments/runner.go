package environments

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/common/collections"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/filestore"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

var (
	errRcloneConfigWrite         = errors.New("rclone-filestore config write failed")
	errRcloneProcessStart        = errors.New("rclone-filestore process start failed")
	errRcloneReadiness           = errors.New("rclone-filestore readiness check failed")
	errMemoryRootCreate          = errors.New("local memory mount root create failed")
	errMemoryRootProtect         = errors.New("memory mount root protection failed")
	errMemoryMarkdownWrite       = errors.New("memory markdown write failed")
	errEnvironmentManagerStart   = errors.New("environment manager process start failed")
	errEnvironmentManagerInstall = errors.New("environment manager artifact install failed")
)

// CodeSessionRuntime exposes the managed-agent Code Session operations needed
// by Runner without coupling it to the concrete service implementation.
type CodeSessionRuntime interface {
	SandboxIngressToken(context.Context, db.Session, string, string) (string, error)
	CreateManagedAgentCodeSession(context.Context, codesessions.ManagedAgentCreateInput) (codesessions.ManagedAgentCreateResult, error)
	RecoverManagedAgentCodeSession(context.Context, codesessions.ManagedAgentRecoverInput) (codesessions.ManagedAgentCreateResult, error)
	TerminateManagedAgentCodeSession(context.Context, db.Session, string) error
	TerminateManagedAgentLaunch(context.Context, db.Session, string, int64) error
}

// RuntimeSkillResolver resolves the immutable agent snapshot into skills that
// the sandbox provider can mount for this launch.
type RuntimeSkillResolver interface {
	ResolveAgentSnapshot(context.Context, string, json.RawMessage) ([]skillsapi.RuntimeSkill, error)
}

// FilestoreTokenIssuer signs the read-write and read-only credentials used by
// the sandbox's fixed rclone mounts.
type FilestoreTokenIssuer interface {
	Issue(filestore.TokenIdentity) (string, error)
	IssueReadonly(filestore.TokenIdentity) (string, error)
}

// RunnerDependencies contains the complete set of collaborators required by a
// Runner. NewRunner validates these once so runtime branches do not silently
// disable Code Session, skill, or filestore behavior when a dependency is nil.
type RunnerDependencies struct {
	DB                            *db.DB
	Provider                      e2bruntime.Provider
	Config                        config.Config
	CodeSessions                  CodeSessionRuntime
	Skills                        RuntimeSkillResolver
	FilestoreTokens               FilestoreTokenIssuer
	Notifications                 *nats.Conn
	Logger                        *slog.Logger
	UpstreamProxyCACertificatePEM []byte
}

type PendingEnvOAuthResolver func(context.Context, db.Session) ([]vaults.EnvOAuthProviderSnapshot, error)

type Runner struct {
	db                 *db.DB
	provider           e2bruntime.Provider
	cfg                config.Config
	codeSessions       CodeSessionRuntime
	skills             RuntimeSkillResolver
	filestoreTokens    FilestoreTokenIssuer
	notifications      *nats.Conn
	managerArtifacts   *managerArtifactSource
	logger             *slog.Logger
	upstreamProxyCAPEM []byte
	pendingEnvOAuth    PendingEnvOAuthResolver
	failCleanupBudget  time.Duration
}

func (r *Runner) WithPendingEnvOAuth(resolver PendingEnvOAuthResolver) *Runner {
	r.pendingEnvOAuth = resolver
	return r
}

type managedAgentLaunchPreparation struct {
	Session               db.Session
	SessionConfig         json.RawMessage
	RuntimeSources        []json.RawMessage
	WorkDir               string
	Title                 string
	RecoveryCodeSessionID string
	SandboxEnv            map[string]string
	EnvPlaceholders       map[string]string
	MemoryMounts          []memoryRuntimeMount
	RuntimeSkills         []skillsapi.RuntimeSkill
}

type managedAgentRuntimeLaunch struct {
	CodeSessionUUID    string
	CodeSessionID      string
	PublicSessionID    string
	SDKURLPath         string
	Manager            environmentManagerCommand
	Recovered          bool
	Credentials        codesessions.ManagedAgentCreateResult
	PreloadedResources []db.SessionResource
	HasPreloaded       bool
}

const managedAgentRecoveryRetryDelay = 5 * time.Second

// NewRunner constructs a fully usable environment Runner from final runtime
// collaborators. It rejects incomplete dependency sets before workers start.
func NewRunner(deps RunnerDependencies) (*Runner, error) {
	switch {
	case deps.DB == nil:
		return nil, errors.New("environment runner database is required")
	case deps.Provider == nil:
		return nil, errors.New("environment runner sandbox provider is required")
	case deps.CodeSessions == nil:
		return nil, errors.New("environment runner code session runtime is required")
	case deps.Skills == nil:
		return nil, errors.New("environment runner skill resolver is required")
	case deps.FilestoreTokens == nil:
		return nil, errors.New("environment runner filestore token issuer is required")
	case deps.Config.CodeSession.UpstreamProxyMITMEnabled && len(deps.UpstreamProxyCACertificatePEM) == 0:
		return nil, errors.New("environment runner upstream proxy CA certificate is required when MITM is enabled")
	}
	var upstreamProxyCAPEM []byte
	if deps.Config.CodeSession.UpstreamProxyMITMEnabled {
		upstreamProxyCAPEM = append([]byte(nil), deps.UpstreamProxyCACertificatePEM...)
	}

	logger := logging.LoggerOrDefault(deps.Logger)
	return &Runner{
		db:                 deps.DB,
		provider:           deps.Provider,
		cfg:                deps.Config,
		codeSessions:       deps.CodeSessions,
		skills:             deps.Skills,
		filestoreTokens:    deps.FilestoreTokens,
		notifications:      deps.Notifications,
		managerArtifacts:   newManagerArtifactSource(deps.Config.EnvironmentRunner.ManagerArtifact, nil, logger),
		logger:             logger,
		upstreamProxyCAPEM: upstreamProxyCAPEM,
	}, nil
}

func (r *Runner) Start(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	r.managerArtifacts.Preload(ctx)
	if !r.cfg.EnvironmentRunner.Enabled {
		return func() { cancel(); r.managerArtifacts.Wait() }
	}
	var workers sync.WaitGroup
	concurrency := r.cfg.EnvironmentRunner.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	for i := 0; i < concurrency; i++ {
		workerID := fmt.Sprintf("environment-runner-%d", i+1)
		workers.Go(func() { r.loop(ctx, workerID) })
	}
	return func() { cancel(); workers.Wait(); r.managerArtifacts.Wait() }
}

// loop 持续领取并处理排队中的 Environment Work，直到服务通过 ctx 通知它退出。
//
// Runner.Start 会按配置的并发数为每个 worker 启动一个 loop。
// 每轮调用 RunOnce，最多处理一个 Work。RunOnce 返回 processed=true 只表示领到过
// Work，不代表 Sandbox 一定启动成功；此时 loop 会立即检查下一项。没有可领取的 Work
// 时，它等待最多 500ms 再检查，避免空闲时持续查询数据库。单次错误只写日志，不会让
// 后台 worker 退出。
//
// loop 本身没有事务或内存锁。RunOnce 使用数据库的 FOR UPDATE SKIP LOCKED 原子领取
// 最早的可用 Work，并写入 workerID 和 5 秒领取期限，因此并发 worker 不会同时处理
// 同一条记录；worker 在确认领取前退出时，过期记录可以再次被领取。这里也不执行 API
// 鉴权，而是信任已经进入内部队列的 Work，workerID 仅用于领取记录和日志定位。
//
// 例如：
//   - 队列中连续有两个 Work；处理第一项后无需等待，loop 会立即领取第二项。
//   - 队列为空；RunOnce 返回 processed=false，loop 等待下一次 500ms tick。
//   - 已领取 Work，但创建 Sandbox 失败；RunOnce 负责标记失败和清理，loop 记录错误后
//     继续服务其他 Work。
//
// 函数没有返回值。正常情况下只在 ctx 被取消时返回，并停止内部 ticker。数据库状态、
// E2B Sandbox、rclone 和 Environment Manager 等副作用都由 RunOnce 及其下游调用产生。
func (r *Runner) loop(ctx context.Context, workerID string) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		processed, err := r.RunOnce(ctx, workerID)
		if err != nil {
			r.logger.ErrorContext(ctx, "environment runner", "worker_id", workerID, "error", err)
		}
		if processed {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Runner) RunOnce(ctx context.Context, workerID string) (bool, error) {

	// 每次最多领取一条 queued Work。数据库使用 FOR UPDATE SKIP LOCKED
	// 避免并发 worker 领取同一条记录，并以 5 秒 claim 为 Ack 前的短暂保护。
	work, err := r.db.PollNextEnvironmentWork(ctx, workerID, 5*time.Second)
	if err != nil || work == nil {
		// false 表示本轮没有取得 Work：可能是队列为空，也可能是领取 SQL 失败。
		return false, err
	}

	runCtx, run := startRunnerRun(ctx, *work)
	if run.trigger == runnerTriggerStaleRecovery {
		r.logger.WarnContext(runCtx, "environment work stale recovery claimed", "work_id", work.ExternalID, "session_id", work.SessionExternalID, "state", work.State)
	}
	processed, err := r.runClaimedWork(runCtx, run, work)
	run.end(runCtx, err)
	return processed, err
}

func (r *Runner) runClaimedWork(ctx context.Context, run *runnerRun, work *db.EnvironmentWork) (bool, error) {
	ctx = run.begin(ctx, "prepare")
	env, err := r.db.GetEnvironmentByUUID(ctx, work.WorkspaceUUID, work.EnvironmentUUID)
	if err != nil {
		return true, err
	}
	if selfHostedEnvironment(env) {
		if r.cfg.EnvironmentRunner.AgentMode != "brain" {
			return true, errWorkerDispatchUnavailable
		}
		return true, r.startExternalWorker(ctx, run, env, work)
	}
	if _, err := r.db.AckEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID); err != nil {
		return true, err
	}
	if r.cfg.EnvironmentRunner.AgentMode == "brain" && cloudEnvironment(env) {
		err := r.startExternalWorker(ctx, run, env, work)
		if err != nil {
			r.failWorkBeforeSandbox(ctx, *work, err)
		}
		return true, err
	}
	_, _, created, err := r.createEnvironmentSandboxWithResult(ctx, run, env, work, nil)
	return created, err
}

func (r *Runner) createEnvironmentSandbox(ctx context.Context, run *runnerRun, env db.Environment, work *db.EnvironmentWork, existingLaunch *managedAgentRuntimeLaunch) (bool, error) {
	_, _, created, err := r.createEnvironmentSandboxWithResult(ctx, run, env, work, existingLaunch)
	return created, err
}

type prebuiltSandboxInputs struct {
	rcloneLaunch  *rcloneFilestoreLaunch
	managerLaunch *managedAgentRuntimeLaunch
	readySub      sandboxToolCallReadySubscription
}

func (r *Runner) prebuildBrainSandboxInputs(
	ctx context.Context, run *runnerRun, env db.Environment, work db.EnvironmentWork,
	sandboxUUID string, provisionPackages bool, preparation *managedAgentLaunchPreparation, existingLaunch *managedAgentRuntimeLaunch,
) (prebuiltSandboxInputs, error) {
	if preparation == nil || existingLaunch == nil || provisionPackages || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return prebuiltSandboxInputs{}, nil
	}
	rcloneLaunch, err := r.prepareRcloneFilestoreLaunch(ctx, preparation.Session, sandboxUUID, preparation.MemoryMounts)
	if err != nil {
		return prebuiltSandboxInputs{}, fmt.Errorf("prepare rclone-filestore launch: %w", err)
	}
	managerLaunch, err := r.prepareSandboxRuntimeLaunch(ctx, run, env, work, *preparation, existingLaunch, sandboxUUID)
	if err != nil {
		return prebuiltSandboxInputs{}, fmt.Errorf("create managed-agent runtime launch: %w", err)
	}
	return prebuiltSandboxInputs{
		rcloneLaunch:  &rcloneLaunch,
		managerLaunch: &managerLaunch,
		readySub:      r.beginSandboxToolCallReadyWait(ctx, sandboxUUID),
	}, nil
}

func (r *Runner) startEnvironmentManager(stageCtx, runtimeCtx context.Context, providerSandboxID string, launch managedAgentRuntimeLaunch, skipGitConfig bool) error {
	managerCtx := trace.ContextWithSpan(runtimeCtx, trace.SpanFromContext(stageCtx))
	managerCommand := environmentManagerShellCommand(launch.CodeSessionID, r.cfg, r.upstreamProxyCAPEM, skipGitConfig)
	if err := r.provider.StartBackgroundCommand(managerCtx, providerSandboxID, managerCommand, launch.Manager.Payload); err != nil {
		return r.logManagedAgentRuntimeStageFailure(stageCtx, "environment_manager_start", errEnvironmentManagerStart, err)
	}
	return nil
}

func (r *Runner) createEnvironmentSandboxWithResult(ctx context.Context, run *runnerRun, env db.Environment, work *db.EnvironmentWork, existingLaunch *managedAgentRuntimeLaunch) (db.EnvironmentSandbox, time.Time, bool, error) {
	sandboxID, err := ids.New("envsbx_")
	if err != nil {
		r.failWorkBeforeSandbox(ctx, *work, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}

	if err := r.prepareManagedAgentNetworkMetadata(ctx, env, work); err != nil {
		r.failWorkBeforeSandbox(ctx, *work, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	resolution, choice, err := r.resolveEnvironmentSandbox(env, work)
	if err != nil {
		r.failWorkBeforeSandbox(ctx, *work, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	r.reportTemplateSource(ctx, run, env, work, resolution.Template, choice)
	preinstalled := choice.source != templateSourceDefault

	preparation, err := r.prepareManagedAgentLaunch(ctx, env, work, existingLaunch)
	if err != nil {
		r.failWorkBeforeSandbox(ctx, *work, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	if preparation != nil {
		preparation.SandboxEnv = resolution.Envs
	}

	run.markRecovered(isRecoveryLaunch(preparation))

	ctx = run.begin(ctx, "sandbox_record")
	record, err := r.db.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID:                  uuid.NewV4().String(),
		ExternalID:            sandboxID,
		OrganizationUUID:      work.OrganizationUUID,
		WorkspaceUUID:         work.WorkspaceUUID,
		EnvironmentUUID:       work.EnvironmentUUID,
		EnvironmentExternalID: work.EnvironmentExternalID,
		WorkUUID:              &work.UUID,
		WorkExternalID:        &work.ExternalID,
		Provider:              "e2b",
		Template:              resolution.Template,
		State:                 "creating",
		Metadata:              work.Metadata,
		CreatedAt:             time.Now().UTC(),
	})
	if err != nil {
		r.failWorkBeforeSandbox(ctx, *work, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}

	if record.ExternalID != sandboxID {
		if record.State == "stopping" && existingLaunch == nil {
			if _, requeueErr := r.db.RequeueEnvironmentWorkIfRecoverable(ctx, *work, time.Now().UTC().Add(managedAgentRecoveryRetryDelay), false); requeueErr != nil {
				r.logger.ErrorContext(ctx, "requeue work waiting on stopping sandbox", "work_id", work.ExternalID, "sandbox_id", record.ExternalID, "error", requeueErr)
			}
		}
		return db.EnvironmentSandbox{}, time.Time{}, false, nil
	}

	manifest, provision, err := buildPackageManifest(env.Config)
	if err != nil {
		ctx = run.begin(ctx, "packages")
		r.failCreatedSandbox(ctx, record, work, "", err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	provisionPackages := provision && !preinstalled

	prebuilt, err := r.prebuildBrainSandboxInputs(ctx, run, env, *work, record.UUID, provisionPackages, preparation, existingLaunch)
	if err != nil {
		r.failCreatedSandbox(ctx, record, work, "", err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	defer prebuilt.readySub.close()

	ctx = run.begin(ctx, "e2b_create")
	createStartedAt := time.Now()
	createMetadata := make(map[string]string, len(resolution.Metadata)+1)
	for k, v := range resolution.Metadata {
		createMetadata[k] = v
	}
	createMetadata["oma_sandbox_uuid"] = record.UUID
	resolution.Metadata = createMetadata
	sandbox, err := r.provider.Create(ctx, env, work, resolution)
	if err != nil {
		r.failCreatedSandbox(ctx, record, work, "", err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	providerSandboxID := sandbox.ID

	parentCtx := ctx
	if err := ctx.Err(); err != nil {
		r.failCreatedSandboxAttempt(ctx, record, work, providerSandboxID, err, sandboxBindConfirmedUnbound)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	preparationCtx, stopLease, lastLeaseAt, bindState, err := r.startSandboxPreparation(ctx, record, *work, providerSandboxID, createStartedAt)
	if err != nil {
		r.failCreatedSandboxAttempt(ctx, record, work, providerSandboxID, err, bindState)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	defer stopLease()
	runtimeCtx, finishBackground := sandboxPreparationBackgroundContext(parentCtx, preparationCtx)
	defer finishBackground(false)
	ctx = preparationCtx

	if err := r.syncWorkProviderMetadata(ctx, work, providerSandboxID, preparation != nil, existingLaunch != nil); err != nil {
		r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}

	proceed, prestartedLaunch, managerReady, err := r.prepareSandboxRuntime(ctx, runtimeCtx, run, record, work, providerSandboxID, manifest, provisionPackages, preparation, existingLaunch, prebuilt)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	if !proceed {
		return db.EnvironmentSandbox{}, time.Time{}, true, nil
	}

	leaseExp, startedLaunch, err := r.finalizeCreatedSandbox(ctx, runtimeCtx, run, env, record, work, providerSandboxID, preparation, existingLaunch, prestartedLaunch, managerReady, lastLeaseAt)
	if err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}

	if err := r.finishSandboxPreparation(finishBackground, *work, preparation, startedLaunch, func(err error) {
		r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
	}); err != nil {
		return db.EnvironmentSandbox{}, time.Time{}, true, err
	}
	if !leaseExp.IsZero() && providerSandboxID != "" {
		record.State = "running"
		record.ProviderSandboxID = &providerSandboxID
		record.LeaseExpiresAt = &leaseExp
		return record, leaseExp.Add(-r.sandboxTimeout()), true, nil
	}
	return record, time.Time{}, true, nil
}

func (r *Runner) finalizeCreatedSandbox(
	ctx, runtimeCtx context.Context, run *runnerRun, env db.Environment, record db.EnvironmentSandbox,
	work *db.EnvironmentWork, providerSandboxID string, preparation *managedAgentLaunchPreparation,
	existingLaunch, prestartedLaunch *managedAgentRuntimeLaunch, managerReady bool, lastLeaseAt func() time.Time,
) (time.Time, *managedAgentRuntimeLaunch, error) {
	ctx = run.begin(ctx, "mark_running")
	var leaseExp time.Time
	var err error
	if preparation == nil || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		if leaseExp, err = r.markSandboxRunningWithLease(ctx, record, providerSandboxID, db.SandboxPhaseIdleRunning, lastLeaseAt()); err != nil {
			r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
			return time.Time{}, nil, err
		}
	}
	if !(existingLaunch != nil && work.State == "active" && r.cfg.EnvironmentRunner.AgentMode == "brain") {
		if _, err := r.db.HeartbeatEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, "", 60, formatTime); err != nil {
			r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
			return time.Time{}, nil, err
		}
	}
	if preparation == nil {
		return leaseExp, nil, nil
	}
	launch, serialReadySub, err := r.ensureStartedManagedAgentLaunch(ctx, runtimeCtx, run, env, record, work, providerSandboxID, preparation, existingLaunch, prestartedLaunch)
	if err != nil {
		return time.Time{}, nil, err
	}
	defer serialReadySub.close()
	if r.cfg.EnvironmentRunner.AgentMode == "brain" {
		if leaseExp, err = r.markBrainSandboxRunningWithLease(ctx, run, record, providerSandboxID, launch.CodeSessionUUID, managerReady, serialReadySub, lastLeaseAt); err != nil {
			if errors.Is(err, db.ErrInvalidState) {
				r.retireConflictedBrainSandbox(ctx, record, work, providerSandboxID, preparation.Session, launch, err)
				return time.Time{}, nil, err
			}
			r.failManagedAgentRuntime(ctx, record, work, providerSandboxID, preparation.Session, launch, err)
			return time.Time{}, nil, err
		}
	}
	if existingLaunch == nil {
		if err := r.finishManagedAgentRuntime(ctx, run, preparation.Session, *work, launch); err != nil {
			r.failManagedAgentRuntime(ctx, record, work, providerSandboxID, preparation.Session, launch, err)
			return time.Time{}, nil, fmt.Errorf("publish managed-agent runtime metadata: %w", err)
		}
	}
	return leaseExp, &launch, nil
}

func (r *Runner) syncWorkProviderMetadata(ctx context.Context, work *db.EnvironmentWork, providerSandboxID string, hasPreparation, reusedWithLaunch bool) error {
	if (reusedWithLaunch && r.cfg.EnvironmentRunner.AgentMode == "brain") || (providerSandboxID == "" && !hasPreparation) {
		return nil
	}
	nextMeta := work.Metadata
	if providerSandboxID != "" {
		var err error
		if nextMeta, err = patchJSONMetadata(work.Metadata, map[string]any{"provider_sandbox_id": providerSandboxID}); err != nil {
			return err
		}
	}
	updated, err := r.db.UpdateEnvironmentWorkMetadata(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, nextMeta)
	if err != nil {
		return err
	}
	if updated.UUID != "" {
		*work = updated
	}
	return nil
}

func (r *Runner) ensureStartedManagedAgentLaunch(
	ctx, runtimeCtx context.Context, run *runnerRun, env db.Environment, record db.EnvironmentSandbox,
	work *db.EnvironmentWork, providerSandboxID string, preparation *managedAgentLaunchPreparation,
	existingLaunch, prestartedLaunch *managedAgentRuntimeLaunch,
) (managedAgentRuntimeLaunch, sandboxToolCallReadySubscription, error) {
	if prestartedLaunch != nil {
		return *prestartedLaunch, sandboxToolCallReadySubscription{}, nil
	}
	launch, err := r.prepareSandboxRuntimeLaunch(ctx, run, env, *work, *preparation, existingLaunch, record.UUID)
	if err != nil {
		r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
		return managedAgentRuntimeLaunch{}, sandboxToolCallReadySubscription{}, fmt.Errorf("create managed-agent runtime launch: %w", err)
	}
	var readySub sandboxToolCallReadySubscription
	if r.cfg.EnvironmentRunner.AgentMode == "brain" {
		readySub = r.beginSandboxToolCallReadyWait(ctx, record.UUID)
	}
	ctx = run.begin(ctx, "manager_start")
	skipGitConfig := r.cfg.EnvironmentRunner.AgentMode == "brain" && len(preparation.RuntimeSources) == 0
	if err := r.startEnvironmentManager(ctx, runtimeCtx, providerSandboxID, launch, skipGitConfig); err != nil {
		readySub.close()
		r.failManagedAgentRuntime(ctx, record, work, providerSandboxID, preparation.Session, launch, err)
		return managedAgentRuntimeLaunch{}, sandboxToolCallReadySubscription{}, err
	}
	return launch, readySub, nil
}

func (r *Runner) runSandboxPreparationStages(
	ctx, runtimeCtx context.Context,
	run *runnerRun,
	record db.EnvironmentSandbox,
	providerSandboxID string,
	provisionPackages bool,
	preparation *managedAgentLaunchPreparation,
	existingLaunch *managedAgentRuntimeLaunch,
	prebuilt prebuiltSandboxInputs,
) (*managedAgentRuntimeLaunch, bool, error) {
	stageParentCtx, cancelStages := context.WithCancelCause(ctx)
	defer cancelStages(nil)
	stageRuntimeCtx, finishStageRuntime := sandboxPreparationBackgroundContext(runtimeCtx, stageParentCtx)
	var prestartLaunch *managedAgentRuntimeLaunch
	var startManager func(context.Context, bool) error
	managerReady := false
	if preparation != nil && !provisionPackages && existingLaunch != nil && r.cfg.EnvironmentRunner.AgentMode == "brain" {
		skipGitConfig := len(preparation.RuntimeSources) == 0
		startManager = func(stageCtx context.Context, nestedStartStage bool) error {
			if err := stageCtx.Err(); err != nil {
				return err
			}
			launchCopy := *prebuilt.managerLaunch
			prestartLaunch = &launchCopy
			startFn := func(callCtx context.Context) error {
				return r.startEnvironmentManager(callCtx, stageRuntimeCtx, providerSandboxID, launchCopy, skipGitConfig)
			}
			if nestedStartStage {
				if err := run.runStage(stageCtx, "manager_start", startFn); err != nil {
					return err
				}
			} else if err := startFn(stageCtx); err != nil {
				return err
			}
			if err := run.runStage(stageCtx, "sandbox_tool_calls_ready", func(readyCtx context.Context) error {
				return r.awaitSandboxToolCallReady(readyCtx, record, prebuilt.readySub, false)
			}); err != nil {
				return err
			}
			managerReady = true
			return nil
		}
	}
	var firstErrOnce sync.Once
	var firstErr runnerStageError
	var stages []runnerStage
	addStage := func(name string, fn func(context.Context) error) {
		stages = append(stages, runnerStage{name: name, run: func(stageCtx context.Context) error {
			err := fn(stageCtx)
			if err != nil {
				var stageErr runnerStageError
				if !errors.As(err, &stageErr) {
					stageErr = runnerStageError{stage: name, err: err}
				}
				firstErrOnce.Do(func() {
					firstErr = stageErr
				})
				cancelStages(stageErr.err)
			}
			return err
		}})
	}
	addStage("packages", func(stageCtx context.Context) error {
		r.persistPackageSources(stageCtx, providerSandboxID)
		return nil
	})
	needInstall := r.managerArtifacts != nil && (preparation != nil || provisionPackages)
	if needInstall || startManager != nil {
		stageName := "manager_install"
		if !needInstall {
			stageName = "manager_start"
		}
		addStage(stageName, func(stageCtx context.Context) error {
			if needInstall {
				if err := r.installEnvironmentManager(stageCtx, providerSandboxID); err != nil {
					return err
				}
			}
			if startManager != nil {
				return startManager(stageCtx, needInstall)
			}
			return nil
		})
	}
	if !provisionPackages {
		addStage("filestore", func(stageCtx context.Context) error {
			if preparation == nil {
				return nil
			}
			return r.prepareSessionFilesystem(stageCtx, stageRuntimeCtx, record, providerSandboxID, preparation, prebuilt.rcloneLaunch)
		})
	}
	err := run.parallel(stageParentCtx, stages)
	if firstErr.err != nil {
		run.stage = firstErr.stage
		err = firstErr.err
	}
	if err == nil {
		err = finishStageRuntime(true)
	} else {
		_ = finishStageRuntime(false)
	}
	return prestartLaunch, managerReady, err
}

func (r *Runner) prepareSandboxRuntime(
	ctx, runtimeCtx context.Context,
	run *runnerRun,
	record db.EnvironmentSandbox,
	work *db.EnvironmentWork,
	providerSandboxID string,
	manifest []byte,
	provisionPackages bool,
	preparation *managedAgentLaunchPreparation,
	existingLaunch *managedAgentRuntimeLaunch,
	prebuilt prebuiltSandboxInputs,
) (bool, *managedAgentRuntimeLaunch, bool, error) {
	prestartLaunch, managerReady, err := r.runSandboxPreparationStages(ctx, runtimeCtx, run, record, providerSandboxID, provisionPackages, preparation, existingLaunch, prebuilt)
	if err != nil {
		if prestartLaunch != nil {
			r.failManagedAgentRuntime(ctx, record, work, providerSandboxID, preparation.Session, *prestartLaunch, err)
		} else {
			r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
		}
		return false, nil, false, err
	}
	if !provisionPackages {
		return true, prestartLaunch, managerReady, nil
	}
	ctx = run.begin(ctx, "package_provision")
	if proceed, err := r.provisionCreatedSandboxPackages(ctx, record, work, providerSandboxID, manifest); err != nil || !proceed {
		return proceed, nil, false, err
	}
	ctx = run.begin(ctx, "filestore")
	if preparation != nil {
		if err := r.prepareSessionFilesystem(ctx, runtimeCtx, record, providerSandboxID, preparation, prebuilt.rcloneLaunch); err != nil {
			r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
			return false, nil, false, err
		}
	}
	return true, nil, false, nil
}

func (r *Runner) prepareSessionFilesystem(ctx, runtimeCtx context.Context, record db.EnvironmentSandbox, providerSandboxID string, preparation *managedAgentLaunchPreparation, prebuilt *rcloneFilestoreLaunch) error {
	var rcloneLaunch rcloneFilestoreLaunch
	if prebuilt != nil {
		rcloneLaunch = *prebuilt
	} else {
		var err error
		if rcloneLaunch, err = r.prepareRcloneFilestoreLaunch(ctx, preparation.Session, record.UUID, preparation.MemoryMounts); err != nil {
			return fmt.Errorf("prepare rclone-filestore launch: %w", err)
		}
	}
	return r.startManagedAgentSessionFilesystem(ctx, runtimeCtx, providerSandboxID, rcloneLaunch)
}

func (r *Runner) markSandboxRunningWithLease(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID, initialPhase string, lastLeaseAt time.Time) (time.Time, error) {
	if lastLeaseAt.IsZero() {
		lastLeaseAt = time.Now()
	}
	leaseExp := lastLeaseAt.UTC().Add(r.sandboxTimeout())
	if err := r.db.MarkEnvironmentSandboxRunningWithPhase(ctx, record.WorkspaceUUID, record.ExternalID, providerSandboxID, initialPhase, leaseExp); err != nil {
		return time.Time{}, err
	}
	return leaseExp, nil
}

const (
	sandboxToolCallReadyFlushTime        = 2 * time.Second
	sandboxToolCallReadyTimeout          = 30 * time.Second
	sandboxToolCallReadyInitialPoll      = 250 * time.Millisecond
	sandboxToolCallReadySteadyPoll       = 500 * time.Millisecond
	sandboxToolCallReadyTailWindow       = time.Second
	sandboxToolCallReadyTailPoll         = 100 * time.Millisecond
	sandboxToolCallReadyFinalReadReserve = 25 * time.Millisecond
)

type sandboxToolCallReadySubscription struct {
	readyCh     <-chan struct{}
	unsubscribe func()
}

func (s sandboxToolCallReadySubscription) close() {
	if s.unsubscribe != nil {
		s.unsubscribe()
	}
}

func (r *Runner) notifyCodeSessionToolCalls(codeSessionUUID string) {
	if r == nil || r.notifications == nil || codeSessionUUID == "" {
		return
	}
	if err := r.notifications.Publish("oma.cs."+codeSessionUUID+".calls", nil); err != nil && r.logger != nil {
		r.logger.Warn("sandbox tool calls wake notification failed", "code_session_uuid", codeSessionUUID, "error", err)
	}
}
func (r *Runner) beginSandboxToolCallReadyWait(ctx context.Context, sandboxUUID string) sandboxToolCallReadySubscription {
	if r.notifications == nil || sandboxUUID == "" {
		return sandboxToolCallReadySubscription{}
	}
	wake := make(chan struct{}, 1)
	natsSub, err := r.notifications.Subscribe("oma.sbx."+sandboxUUID+".ready", func(*nats.Msg) {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	if err != nil || natsSub == nil {
		if r.logger != nil {
			r.logger.WarnContext(ctx, "sandbox tool call ready subscribe failed", "sandbox_id", sandboxUUID, "error", err)
		}
		return sandboxToolCallReadySubscription{}
	}
	flushCtx, cancel := context.WithTimeout(ctx, sandboxToolCallReadyFlushTime)
	flushErr := r.notifications.FlushWithContext(flushCtx)
	cancel()
	if flushErr != nil {
		if r.logger != nil {
			r.logger.WarnContext(ctx, "sandbox tool call ready flush failed", "sandbox_id", sandboxUUID, "error", flushErr)
		}
		_ = natsSub.Unsubscribe()
		return sandboxToolCallReadySubscription{}
	}
	return sandboxToolCallReadySubscription{readyCh: wake, unsubscribe: func() { _ = natsSub.Unsubscribe() }}
}

func nextSandboxReadyPollDelay(now, startedAt, deadline time.Time) (time.Duration, bool) {
	remaining := deadline.Sub(now)
	if remaining <= sandboxToolCallReadyFinalReadReserve {
		return 0, false
	}
	interval := sandboxToolCallReadyInitialPoll
	switch {
	case remaining <= sandboxToolCallReadyTailWindow:
		interval = sandboxToolCallReadyTailPoll
	case now.Sub(startedAt) >= time.Second:
		interval = sandboxToolCallReadySteadyPoll
	}
	if remaining > sandboxToolCallReadyTailWindow && remaining-interval < sandboxToolCallReadyTailWindow {
		interval = remaining - sandboxToolCallReadyTailWindow
	}
	maxDelay := remaining - sandboxToolCallReadyFinalReadReserve
	if interval > maxDelay {
		interval = maxDelay
	}
	return interval, true
}

func (r *Runner) awaitSandboxToolCallReady(ctx context.Context, record db.EnvironmentSandbox, preSub sandboxToolCallReadySubscription, checkInitial bool) error {
	readyCtx, cancel := context.WithTimeout(ctx, sandboxToolCallReadyTimeout)
	defer cancel()
	startedAt := time.Now()
	deadline, _ := readyCtx.Deadline()
	reserveDeadline := deadline.Add(-sandboxToolCallReadyFinalReadReserve)
	checkReady := func() (bool, time.Time, error) {
		readStarted := time.Now()
		ready, err := r.db.IsSandboxToolCallReady(readyCtx, record.OrganizationUUID, record.WorkspaceUUID, record.UUID)
		return ready, readStarted, err
	}
	nextOrFinal := func(allowFinal bool) (time.Duration, bool, bool, error) {
		now := time.Now()
		if delay, ok := nextSandboxReadyPollDelay(now, startedAt, deadline); ok {
			return delay, true, false, nil
		}
		if allowFinal && now.Before(deadline) {
			ready, _, err := checkReady()
			return 0, false, ready, err
		}
		return 0, false, false, nil
	}
	allowInitialFinal := !checkInitial
	if checkInitial {
		ready, readStarted, err := checkReady()
		if err != nil || ready {
			return err
		}
		allowInitialFinal = readStarted.Before(reserveDeadline)
	}
	delay, hasNext, ready, err := nextOrFinal(allowInitialFinal)
	if err != nil || ready {
		return err
	}
	var timer *time.Timer
	var timerCh <-chan time.Time
	if hasNext {
		timer = time.NewTimer(delay)
		defer timer.Stop()
		timerCh = timer.C
	}
	for {
		select {
		case <-readyCtx.Done():
			return readyCtx.Err()
		case <-preSub.readyCh:
			return nil
		case <-timerCh:
			ready, readStarted, err := checkReady()
			if err != nil || ready {
				return err
			}
			nextDelay, ok, finalReady, finalErr := nextOrFinal(readStarted.Before(reserveDeadline))
			if finalErr != nil || finalReady {
				return finalErr
			}
			if ok {
				timer.Reset(nextDelay)
			} else {
				timerCh = nil
			}
		}
	}
}

func (r *Runner) markBrainSandboxRunningWithLease(
	ctx context.Context, run *runnerRun, record db.EnvironmentSandbox,
	providerSandboxID, codeSessionUUID string, managerReady bool, readySub sandboxToolCallReadySubscription,
	lastLeaseAt func() time.Time,
) (time.Time, error) {
	if r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return time.Time{}, nil
	}
	if !managerReady {
		ctx = run.begin(ctx, "sandbox_tool_calls_ready")
		if err := r.awaitSandboxToolCallReady(ctx, record, readySub, true); err != nil {
			return time.Time{}, err
		}
	}
	leaseBase := time.Now()
	if lastLeaseAt != nil {
		if confirmed := lastLeaseAt(); !confirmed.IsZero() {
			leaseBase = confirmed
		}
	}
	leaseExp := leaseBase.UTC().Add(r.sandboxTimeout())
	if err := r.db.MarkBrainSandboxRunningWithPhase(ctx, record.WorkspaceUUID, record.UUID, record.ExternalID, providerSandboxID, db.SandboxPhaseIdleRunning, leaseExp); err != nil {
		return time.Time{}, err
	}
	r.notifyCodeSessionToolCalls(codeSessionUUID)
	return leaseExp, nil
}

func (r *Runner) killProviderSandbox(providerSandboxID string) error {
	if strings.TrimSpace(providerSandboxID) == "" {
		return nil
	}
	killCtx, cancel := context.WithTimeout(context.Background(), sandboxKillTimeout)
	defer cancel()
	return r.provider.Kill(killCtx, providerSandboxID)
}

func (r *Runner) retireConflictedBrainSandbox(
	ctx context.Context,
	record db.EnvironmentSandbox,
	work *db.EnvironmentWork,
	providerSandboxID string,
	session db.Session,
	launch managedAgentRuntimeLaunch,
	cause error,
) {
	r.terminateFailedManagedAgentRuntime(*work, session, launch, cause)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.failCleanupTimeout())
	defer cancel()
	retired, sharedProvider, err := r.db.RetireCreatingEnvironmentSandbox(
		cleanupCtx, record.OrganizationUUID, record.WorkspaceUUID, work.UUID, record.UUID, record.ExternalID, providerSandboxID, cause.Error(),
	)
	if err != nil {
		r.logger.ErrorContext(cleanupCtx, "retire conflicted brain sandbox", "sandbox_id", record.ExternalID, "error", err)
		return
	}
	if !retired || sharedProvider {
		return
	}
	r.killOrDeferOwnedSandbox(context.WithoutCancel(ctx), record, providerSandboxID)
}
func (r *Runner) provisionCreatedSandboxPackages(
	ctx context.Context,
	record db.EnvironmentSandbox,
	work *db.EnvironmentWork,
	providerSandboxID string,
	manifest []byte,
) (bool, error) {
	if collections.IsBlank(providerSandboxID) {
		err := errors.New("provider returned an empty sandbox id for package provisioning")
		r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
		return false, err
	}
	if err := r.provisionPackages(ctx, providerSandboxID, manifest); err != nil {
		if r.failCreatedSandbox(ctx, record, work, providerSandboxID, err) {
			return false, nil
		}
		return false, err
	}
	heartbeat, err := r.db.HeartbeatEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, "", 60, formatTime)
	if err != nil {
		r.failCreatedSandbox(ctx, record, work, providerSandboxID, err)
		return false, err
	}
	if heartbeat.LeaseExtended {
		return true, nil
	}
	r.stopCreatedSandbox(ctx, record, work, providerSandboxID)
	return false, nil
}

func (r *Runner) provisionPackages(ctx context.Context, sandboxID string, manifest []byte) error {
	result, err := r.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command: buildPackageProvisionCommand(r.cfg),
		Stdin:   manifest,
		Timeout: r.cfg.EnvironmentRunner.PackageProvisionTimeout,
	})
	if err != nil {
		return fmt.Errorf("provision environment packages: %w", err)
	}
	return validatePackageProvisioningResult(result)
}

func (r *Runner) failManagedAgentRuntime(
	ctx context.Context,
	record db.EnvironmentSandbox,
	work *db.EnvironmentWork,
	providerSandboxID string,
	session db.Session,
	launch managedAgentRuntimeLaunch,
	cause error,
) {
	r.terminateFailedManagedAgentRuntime(*work, session, launch, cause)
	r.failCreatedSandbox(ctx, record, work, providerSandboxID, cause)
}

func (r *Runner) terminateFailedManagedAgentRuntime(work db.EnvironmentWork, session db.Session, launch managedAgentRuntimeLaunch, cause error) {
	if launch.Recovered {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.codeSessions.TerminateManagedAgentLaunch(cleanupCtx, session, launch.CodeSessionID, launch.Credentials.WorkerEpoch); err != nil {
		r.logger.ErrorContext(
			cleanupCtx,
			"terminate failed managed agent runtime",
			"session_id", work.SessionExternalID, "work_id", work.ExternalID,
			"code_session_id", launch.CodeSessionID,
			"stage_error_type", fmt.Sprintf("%T", cause),
			"error", err,
		)
	}
}

func (r *Runner) failWorkBeforeSandbox(ctx context.Context, work db.EnvironmentWork, cause error) {
	requeued, err := r.db.RequeueEnvironmentWorkIfRecoverable(
		ctx,
		work,
		time.Now().UTC().Add(managedAgentRecoveryRetryDelay),
		errors.Is(cause, codesessions.ErrWorkerEventUnavailable),
	)
	if err == nil && requeued {
		return
	}
	if err != nil {
		r.logger.ErrorContext(ctx, "requeue managed agent sandbox recovery", "work_id", work.ExternalID, "session_id", work.SessionExternalID, "error", err)
	}
	_, _ = r.db.StopEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, true)
}

const (
	sandboxFailCleanupTimeout  = 10 * time.Second
	sandboxFailCleanupAttempts = 3
)

func (r *Runner) failCleanupTimeout() time.Duration {
	if r != nil && r.failCleanupBudget > 0 {
		return r.failCleanupBudget
	}
	return sandboxFailCleanupTimeout
}

func (r *Runner) failOwnedSandboxWithRetry(
	baseCtx context.Context,
	record db.EnvironmentSandbox,
	work db.EnvironmentWork,
	providerSandboxID string,
	cause error,
) (db.EnvironmentSandboxFailResult, error) {
	timeout := r.failCleanupTimeout()
	var result db.EnvironmentSandboxFailResult
	var err error
	for attempt := 1; attempt <= sandboxFailCleanupAttempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(baseCtx, timeout)
		result, err = r.db.FailEnvironmentSandboxAndRequeueRecovery(
			attemptCtx,
			record,
			work,
			providerSandboxID,
			cause,
			time.Now().UTC().Add(managedAgentRecoveryRetryDelay),
		)
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil || !timedOut {
			break
		}
	}
	if err != nil && r.logger != nil {
		r.logger.ErrorContext(
			baseCtx,
			"requeue failed managed agent sandbox recovery",
			"session_id", work.SessionExternalID,
			"work_id", work.ExternalID,
			"error", err,
		)
	}
	return result, err
}

type sandboxBindState uint8

const (
	sandboxBindUnknown sandboxBindState = iota
	sandboxBindConfirmedUnbound
	sandboxBindCommitUncertain
)

func (r *Runner) failCreatedSandbox(ctx context.Context, record db.EnvironmentSandbox, work *db.EnvironmentWork, providerSandboxID string, cause error) bool {
	return r.failCreatedSandboxAttempt(ctx, record, work, providerSandboxID, cause, sandboxBindUnknown)
}

func sharesProviderSandboxID(pending db.EnvironmentSandbox, recordUUID, providerSandboxID string) bool {
	return providerSandboxID != "" && pending.UUID != recordUUID && pending.ProviderSandboxID != nil && *pending.ProviderSandboxID == providerSandboxID
}

func (r *Runner) retireReplacedSandboxPreparation(
	ctx context.Context,
	record, pending db.EnvironmentSandbox,
	workUUID, providerSandboxID string,
	cause error,
) (bool, bool) {
	killVetoed := sharesProviderSandboxID(pending, record.UUID, providerSandboxID)
	retired, sharedProvider, err := r.db.RetireCreatingEnvironmentSandbox(
		ctx, record.OrganizationUUID, record.WorkspaceUUID, workUUID, record.UUID, record.ExternalID, providerSandboxID, cause.Error(),
	)
	if err != nil {
		r.logger.ErrorContext(ctx, "retire replaced sandbox preparation", "sandbox_id", record.ExternalID, "error", err)
		if pending.ProviderSandboxID == nil {
			killVetoed = true
		}
		return false, killVetoed
	}
	return retired, killVetoed || sharedProvider
}

func (r *Runner) sandboxStoppedStatus(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID string) (bool, bool) {
	state, boundID, found, err := r.db.GetEnvironmentSandboxStopTarget(ctx, record.WorkspaceUUID, record.ExternalID)
	if err != nil || !found || state != "stopped" {
		return false, false
	}
	return true, boundID != nil && providerSandboxID != "" && *boundID == providerSandboxID
}

func (r *Runner) killOrDeferOwnedSandbox(baseCtx context.Context, record db.EnvironmentSandbox, providerSandboxID string) {
	killErr := r.killProviderSandbox(providerSandboxID)
	if killErr == nil || providerSandboxID == "" {
		return
	}
	deferCtx, cancel := context.WithTimeout(baseCtx, r.failCleanupTimeout())
	defer cancel()
	deferred, err := r.db.DeferFailedEnvironmentSandboxKill(deferCtx, record.WorkspaceUUID, record.UUID, record.ExternalID, providerSandboxID, killErr.Error())
	if err != nil {
		if r.logger != nil {
			r.logger.ErrorContext(deferCtx, "defer failed sandbox kill to stopping", "sandbox_id", record.ExternalID, "provider_sandbox_id", providerSandboxID, "kill_error", killErr, "error", err)
		}
		return
	}
	if deferred && r.logger != nil {
		r.logger.WarnContext(deferCtx, "deferred failed sandbox kill to lifecycle sweep", "sandbox_id", record.ExternalID, "provider_sandbox_id", providerSandboxID, "error", killErr)
	}
}

func (r *Runner) failCreatedSandboxAttempt(ctx context.Context, record db.EnvironmentSandbox, work *db.EnvironmentWork, providerSandboxID string, cause error, bindState sandboxBindState) bool {
	baseCtx := context.WithoutCancel(ctx)
	killed := false
	killVetoed := false
	confirmedUnbound := bindState == sandboxBindConfirmedUnbound
	killOnce := func(deferOnErr bool) {
		if !killed && !killVetoed {
			killed = true
			if deferOnErr {
				r.killOrDeferOwnedSandbox(baseCtx, record, providerSandboxID)
				return
			}
			_ = r.killProviderSandbox(providerSandboxID)
		}
	}
	defer func() {
		if confirmedUnbound {
			killOnce(false)
		}
	}()
	cause = errors.Join(cause, context.Cause(ctx))
	cleanupCtx, cancel := context.WithTimeout(baseCtx, r.failCleanupTimeout())
	defer cancel()
	ctx = cleanupCtx
	pending, found, pendingErr := r.db.GetPendingEnvironmentSandboxForWork(ctx, *work)
	if pendingErr == nil {
		if found && pending.UUID != record.UUID {
			retired, vetoed := r.retireReplacedSandboxPreparation(ctx, record, pending, work.UUID, providerSandboxID, cause)
			killVetoed = vetoed
			if !retired {
				return false
			}
			killOnce(true)
			return true
		}
		if found && pending.UUID == record.UUID {
			if pending.ProviderSandboxID == nil || (providerSandboxID != "" && *pending.ProviderSandboxID != providerSandboxID) {
				confirmedUnbound = true
			}
			if pending.State == "stopping" {
				return true
			}
		} else if !found {
			if stopped, boundToProvider := r.sandboxStoppedStatus(ctx, record, providerSandboxID); stopped {
				if !boundToProvider && bindState != sandboxBindUnknown {
					confirmedUnbound = true
				}
				return true
			}
		}
	}
	currentWork, err := r.db.GetEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
	if err == nil && (currentWork.State == "stopping" || currentWork.State == "stopped") {
		*work = currentWork
		r.stopCreatedSandbox(ctx, record, work, providerSandboxID)
		killed = true
		return true
	}
	if err == nil {
		*work = currentWork
	}
	failResult, failErr := r.failOwnedSandboxWithRetry(baseCtx, record, *work, providerSandboxID, cause)
	if failErr != nil {
		if bindState == sandboxBindCommitUncertain {
			confirmedUnbound = true
		}
		return false
	}
	if failResult.SharedProvider {
		killVetoed = true
	}
	if !failResult.Failed {
		return true
	}
	if failResult.Replaced {
		killOnce(true)
		return true
	}
	if !failResult.Requeued {
		stopCtx, stopCancel := context.WithTimeout(baseCtx, r.failCleanupTimeout())
		_, _ = r.db.StopEnvironmentWork(stopCtx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, true)
		stopCancel()
	}
	killOnce(true)
	return false
}

func (r *Runner) stopCreatedSandbox(ctx context.Context, record db.EnvironmentSandbox, work *db.EnvironmentWork, providerSandboxID string) {
	_, _ = r.db.StopEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, true)
	if providerSandboxID != "" {
		_, _ = r.db.MarkEnvironmentSandboxStopping(ctx, record.WorkspaceUUID, record.ExternalID, "work_stopped", &providerSandboxID, nil)
		if err := r.killProviderSandbox(providerSandboxID); err != nil {
			if r.logger != nil {
				r.logger.WarnContext(ctx, "kill stopped sandbox deferred to sweep", "sandbox_id", record.ExternalID, "provider_sandbox_id", providerSandboxID, "error", err)
			}
			_, _ = r.db.RecordEnvironmentSandboxStoppingError(ctx, record.WorkspaceUUID, record.ExternalID, providerSandboxID, err.Error())
			return
		}
	}
	now := time.Now().UTC()
	_ = r.db.UpdateEnvironmentSandboxState(ctx, record.WorkspaceUUID, record.ExternalID, "stopped", &providerSandboxID, nil, &now)
}

func (r *Runner) prepareManagedAgentLaunch(
	ctx context.Context,
	env db.Environment,
	work *db.EnvironmentWork,
	existingLaunch *managedAgentRuntimeLaunch,
) (*managedAgentLaunchPreparation, error) {
	if r == nil || work == nil {
		return nil, nil
	}
	if !cloudEnvironment(env) && !selfHostedEnvironment(env) {
		return nil, nil
	}
	session, found, err := r.db.GetSessionByUUID(ctx, work.WorkspaceUUID, work.SessionUUID)
	if err != nil {
		return nil, fmt.Errorf("load managed agent Session: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("load managed agent Session: %w", db.ErrNotFound)
	}
	recoveryCodeSessionID := ""
	if existingLaunch != nil && existingLaunch.CodeSessionID != "" {
		recoveryCodeSessionID = existingLaunch.CodeSessionID
	} else {
		codeSession, csErr := r.db.GetActiveCodeSessionForEnvironmentWork(ctx, *work, session.UUID)
		if csErr == nil {
			recoveryCodeSessionID = codeSession.ExternalID
		} else if !errors.Is(csErr, db.ErrNotFound) {
			return nil, fmt.Errorf("load managed agent recovery Code Session: %w", csErr)
		}
	}
	var resources []db.SessionResource
	if existingLaunch != nil && existingLaunch.HasPreloaded {
		resources = existingLaunch.PreloadedResources
	} else {
		resources, err = r.db.ListSessionResources(ctx, session.WorkspaceUUID, session.ExternalID)
		if err != nil {
			return nil, fmt.Errorf("list managed agent Session resources: %w", err)
		}
	}
	var runtimeSkills []skillsapi.RuntimeSkill
	if recoveryCodeSessionID == "" {
		runtimeSkills, err = r.resolveRuntimeSkills(ctx, session)
		if err != nil {
			return nil, fmt.Errorf("resolve managed agent skills: %w", err)
		}
		if err := r.replaceRuntimeSkillArchives(ctx, session, runtimeSkills); err != nil {
			return nil, err
		}
	}
	runtimeResources, err := resolveManagedAgentRuntimeResources(resources)
	if err != nil {
		if errors.Is(err, errMemorySnapshotInvalid) {
			return nil, r.logManagedAgentRuntimeStageFailure(ctx, "memory_mount_resolve", errMemorySnapshotInvalid, err)
		}
		return nil, fmt.Errorf("resolve managed agent resources: %w", err)
	}
	if !r.cfg.CodeSession.UpstreamProxyMITMEnabled {
		for _, resource := range resources {
			if resource.ResourceType == sessionresource.GitRepositoryType {
				return nil, errGitResourcesRequireMITM
			}
		}
	}
	runtimeResources.runtimeSkills = runtimeSkills
	runtimeResources.environmentConfig = env.Config
	if r.cfg.EnvironmentRunner.AgentMode == "brain" {
		runtimeResources.workerTransport = "claim"
	}
	sessionConfig, err := managedAgentSessionConfig(session, runtimeResources, runtimeSkills, r.cfg.Env)
	if err != nil {
		return nil, err
	}
	envPlaceholders, err := r.prepareEnvCredentialPlaceholders(ctx, session, env.Config)
	if err != nil {
		return nil, err
	}
	workDir := runtimeResources.workDir
	title := ""
	if session.Title != nil {
		title = *session.Title
	}
	return &managedAgentLaunchPreparation{
		Session:               session,
		SessionConfig:         sessionConfig,
		RuntimeSources:        runtimeResources.sources,
		WorkDir:               workDir,
		Title:                 title,
		RecoveryCodeSessionID: recoveryCodeSessionID,
		EnvPlaceholders:       envPlaceholders,
		MemoryMounts:          runtimeResources.memoryMounts,
		RuntimeSkills:         runtimeSkills,
	}, nil
}

func (r *Runner) prepareEnvCredentialPlaceholders(ctx context.Context, session db.Session, envConfig json.RawMessage) (map[string]string, error) {
	if len(session.VaultIDs) == 0 {
		return nil, nil
	}
	credentials, err := r.db.ListActiveVaultCredentialsForVaultIDs(ctx, session.WorkspaceUUID, session.VaultIDs)
	if err != nil {
		return nil, fmt.Errorf("list vault credentials for env mount: %w", err)
	}
	var binding struct {
		Mode string `json:"credential_binding_mode"`
	}
	if err := jsonv2.Unmarshal(session.Metadata, &binding); err != nil {
		return nil, err
	}
	credentials = vaults.SelectCredentialBindings(db.CredentialScope{VaultIDs: session.VaultIDs, PinBindings: binding.Mode == "first_vault"}, credentials)
	placeholders, err := vaults.PrepareEnvCredentialMount(r.cfg.CodeSession.UpstreamProxyMITMEnabled, credentials)
	if err != nil {
		return nil, err
	}
	if r.cfg.CodeSession.UpstreamProxyMITMEnabled && r.pendingEnvOAuth != nil {
		candidates, err := r.pendingEnvOAuth(ctx, session)
		if err != nil {
			r.logger.WarnContext(ctx, "resolve pending env oauth placeholders failed",
				"session_id", session.ExternalID,
				"error", err,
			)
		} else {
			if configuredVars, cfgErr := environmentVariablesFromConfig(envConfig); cfgErr == nil {
				candidates = filterPendingEnvOAuthByConfiguredEnv(candidates, configuredVars)
			}
			placeholders = vaults.MergePendingEnvOAuthPlaceholders(placeholders, session.UUID, candidates)
		}
	}
	return placeholders, nil
}

func filterPendingEnvOAuthByConfiguredEnv(candidates []vaults.EnvOAuthProviderSnapshot, configured map[string]string) []vaults.EnvOAuthProviderSnapshot {
	if len(candidates) == 0 || len(configured) == 0 {
		return candidates
	}
	filtered := make([]vaults.EnvOAuthProviderSnapshot, 0, len(candidates))
	for _, candidate := range candidates {
		if value, exists := configured[candidate.DefaultSecretName]; exists && value != "" {
			continue
		}
		filtered = append(filtered, candidate)
	}
	return filtered
}

func (r *Runner) prepareSandboxRuntimeLaunch(ctx context.Context, run *runnerRun, env db.Environment, work db.EnvironmentWork, preparation managedAgentLaunchPreparation, existing *managedAgentRuntimeLaunch, sandboxUUID string) (managedAgentRuntimeLaunch, error) {
	var launch managedAgentRuntimeLaunch
	if existing == nil {
		created, err := r.createManagedAgentRuntimeLaunch(run.begin(ctx, "code_session"), env, work, preparation)
		if err != nil {
			return managedAgentRuntimeLaunch{}, err
		}
		launch = created
	} else {
		launch = *existing
	}
	if r.cfg.EnvironmentRunner.AgentMode == "brain" {
		token, err := r.codeSessions.SandboxIngressToken(ctx, preparation.Session, launch.CodeSessionID, sandboxUUID)
		if err != nil {
			return managedAgentRuntimeLaunch{}, err
		}
		enableProxy := brainUpstreamProxyEnabled(r.cfg, env.Config, preparation.EnvPlaceholders, preparation.RuntimeSources)
		manager, err := brainSandboxManagerCommandWithOptions(launch.CodeSessionID, preparation.WorkDir, r.cfg, preparation.SandboxEnv, preparation.EnvPlaceholders, token, preparation.RuntimeSources, enableProxy)
		if err != nil {
			return managedAgentRuntimeLaunch{}, err
		}
		launch.Manager = manager
	}
	return launch, nil
}

func (r *Runner) createManagedAgentRuntimeLaunch(
	ctx context.Context,
	env db.Environment,
	work db.EnvironmentWork,
	preparation managedAgentLaunchPreparation,
) (managedAgentRuntimeLaunch, error) {
	var local codesessions.ManagedAgentCreateResult
	var err error
	if preparation.RecoveryCodeSessionID != "" {
		local, err = r.codeSessions.RecoverManagedAgentCodeSession(ctx, codesessions.ManagedAgentRecoverInput{
			Session:       preparation.Session,
			CodeSessionID: preparation.RecoveryCodeSessionID,
		})
	} else {
		local, err = r.codeSessions.CreateManagedAgentCodeSession(ctx, codesessions.ManagedAgentCreateInput{
			Session:                    preparation.Session,
			Environment:                env,
			EnvironmentWork:            work,
			Model:                      modelIDFromAgentSnapshot(preparation.Session.AgentSnapshot),
			Title:                      preparation.Title,
			WorkDir:                    preparation.WorkDir,
			PermissionMode:             "bypassPermissions",
			DangerouslySkipPermissions: true,
			Config:                     preparation.SessionConfig,
		})
	}
	if err != nil {
		return managedAgentRuntimeLaunch{}, err
	}
	if r.cfg.EnvironmentRunner.AgentMode == "brain" {
		return managedAgentRuntimeLaunch{CodeSessionUUID: local.CodeSessionUUID, CodeSessionID: local.CodeSessionID, PublicSessionID: local.PublicSessionID, SDKURLPath: local.SDKURLPath, Recovered: preparation.RecoveryCodeSessionID != "", Credentials: local}, nil
	}
	runtimeSessionConfig, err := buildManagedAgentRuntimeMCPConfig(
		preparation.SessionConfig,
		local.CodeSessionID,
		local.SessionIngressToken,
		r.cfg,
	)
	var payload []byte
	if err == nil {
		payload, err = buildEnvironmentManagerV0Payload(
			local.CodeSessionID,
			local.SessionIngressToken,
			local.OAuthAccessToken,
			local.WorkerEpoch,
			preparation.WorkDir,
			runtimeSessionConfig,
			r.cfg,
			preparation.EnvPlaceholders,
		)
	}
	if err != nil {
		if preparation.RecoveryCodeSessionID == "" {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = r.codeSessions.TerminateManagedAgentCodeSession(
				cleanupCtx,
				preparation.Session,
				local.CodeSessionID,
			)
		}
		return managedAgentRuntimeLaunch{}, err
	}
	return managedAgentRuntimeLaunch{
		CodeSessionID:   local.CodeSessionID,
		PublicSessionID: local.PublicSessionID,
		SDKURLPath:      local.SDKURLPath,
		Manager:         environmentManagerCommand{Payload: payload},
		Recovered:       preparation.RecoveryCodeSessionID != "",
	}, nil
}

func (r *Runner) publishManagedAgentRuntime(
	ctx context.Context,
	session db.Session,
	work db.EnvironmentWork,
	launch managedAgentRuntimeLaunch,
) error {
	metadataPatch, err := json.Marshal(map[string]any{
		"claude_code_session_id":        launch.CodeSessionID,
		"claude_code_public_session_id": launch.PublicSessionID,
		"claude_code_sdk_url_path":      launch.SDKURLPath,
		"runtime":                       "claude_code_local",
	})
	if err != nil {
		return err
	}
	return r.db.BindManagedAgentRuntimeMetadata(
		ctx,
		session,
		work,
		metadataPatch,
		metadataPatch,
	)
}

func (r *Runner) startManagedAgentSessionFilesystem(ctx, runtimeCtx context.Context, sandboxID string, launch rcloneFilestoreLaunch) error {
	if len(launch.MemoryMounts) > 0 {
		if err := r.runSandboxCommand(ctx, sandboxID, memoryRootMkdirCommand(), rcloneCommandGraceTimeout); err != nil {
			return r.logManagedAgentRuntimeStageFailure(ctx, "memory_root_mkdir", errMemoryRootCreate, err)
		}
	}
	if err := r.runSandboxCommand(ctx, sandboxID, sessionOutputsAliasCommand(rcloneOutputsDestination, sessionOutputsPath), rcloneCommandGraceTimeout); err != nil {
		return r.logManagedAgentRuntimeStageFailure(ctx, "outputs_alias", errOutputsAliasCreate, err)
	}
	if err := r.startRcloneFilestore(ctx, runtimeCtx, sandboxID, launch); err != nil {
		return err
	}
	if len(launch.MemoryMounts) == 0 {
		return nil
	}
	if err := r.provider.WriteFile(ctx, sandboxID, memoryMarkdownSandboxPath, []byte(renderMemoryMarkdown(launch.MemoryMounts))); err != nil {
		return r.logManagedAgentRuntimeStageFailure(ctx, "memory_markdown_write", errMemoryMarkdownWrite, err)
	}
	if err := r.runSandboxCommand(ctx, sandboxID, memoryRootReadonlyCommand(), rcloneCommandGraceTimeout); err != nil {
		return r.logManagedAgentRuntimeStageFailure(ctx, "memory_root_protect", errMemoryRootProtect, err)
	}
	return nil
}

func (r *Runner) startRcloneFilestore(ctx, runtimeCtx context.Context, sandboxID string, launch rcloneFilestoreLaunch) error {
	if err := r.provider.WriteFile(ctx, sandboxID, rcloneConfigPath, launch.ConfigPayload); err != nil {
		_ = r.runSandboxCommand(ctx, sandboxID, rcloneConfigCleanupCommand(), rcloneCommandGraceTimeout)
		return r.logRcloneStageFailure(ctx, "config_write", errRcloneConfigWrite, err)
	}
	if err := r.provider.StartBackgroundCommand(trace.ContextWithSpan(runtimeCtx, trace.SpanFromContext(ctx)), sandboxID, rcloneStartCommand(), nil); err != nil {
		_ = r.runSandboxCommand(ctx, sandboxID, rcloneConfigCleanupCommand(), rcloneCommandGraceTimeout)
		return r.logRcloneStageFailure(ctx, "process_start", errRcloneProcessStart, err)
	}
	cleaned, err := r.waitForRcloneReadyAndCleanup(ctx, sandboxID, rcloneReadyTimeout)
	if err != nil {
		_ = r.runSandboxCommand(ctx, sandboxID, rcloneConfigCleanupCommand(), rcloneCommandGraceTimeout)
		return r.logRcloneStageFailure(ctx, "readiness", errRcloneReadiness, err)
	}
	if !cleaned {
		r.removeRcloneConfig(ctx, sandboxID)
	}
	return nil
}

func (r *Runner) waitForRcloneReadyAndCleanup(ctx context.Context, sandboxID string, timeout time.Duration) (bool, error) {
	result, err := r.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{
		Command: rcloneWaitAndCleanupCommand(timeout),
		Timeout: timeout + rcloneCommandGraceTimeout,
	})
	if err != nil {
		return false, fmt.Errorf("wait ready marker: %w", err)
	}
	if result.ExitCode == 0 {
		return true, nil
	}
	if result.ExitCode == rcloneWaitCleanupFailureExit {
		return false, nil
	}
	if result.ExitCode == rcloneWaitReadyTimeoutExit {
		return false, fmt.Errorf("timed out after %s", timeout)
	}
	return false, fmt.Errorf(
		"rclone ready wait exited with code %d: stdout=%q stderr=%q",
		result.ExitCode,
		truncateSandboxCommandOutput(result.Stdout),
		truncateSandboxCommandOutput(result.Stderr),
	)
}

func (r *Runner) removeRcloneConfig(ctx context.Context, sandboxID string) {
	for attempt := 1; attempt <= rcloneConfigCleanupTries; attempt++ {
		cleanupErr := r.runSandboxCommand(
			ctx,
			sandboxID,
			rcloneConfigCleanupCommand(),
			rcloneCommandGraceTimeout,
		)
		if cleanupErr == nil {
			return
		}
		r.logger.WarnContext(
			ctx,
			"rclone filestore config cleanup",
			"attempt", attempt,
			"error", cleanupErr,
		)
		exists, probeErr := r.provider.FileExists(ctx, sandboxID, rcloneConfigPath)
		if probeErr == nil && !exists {
			return
		}
		if probeErr != nil {
			r.logger.WarnContext(
				ctx,
				"rclone filestore config cleanup probe",
				"attempt", attempt,
				"error", probeErr,
			)
		}
	}
	r.logger.ErrorContext(
		ctx,
		"rclone filestore config cleanup exhausted",
		"attempts", rcloneConfigCleanupTries,
		"config_may_remain", true,
	)
}

func (r *Runner) runSandboxCommand(ctx context.Context, sandboxID, command string, timeout time.Duration) error {
	result, err := r.provider.RunCommand(ctx, sandboxID, e2bruntime.CommandRequest{Command: command, Timeout: timeout})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf(
			"sandbox command exited with code %d: stdout=%q stderr=%q",
			result.ExitCode,
			truncateSandboxCommandOutput(result.Stdout),
			truncateSandboxCommandOutput(result.Stderr),
		)
	}
	return nil
}

func truncateSandboxCommandOutput(value []byte) string {
	trimmed := strings.TrimSpace(strings.ToValidUTF8(string(value), "\uFFFD"))
	const limit = 2048
	if len(trimmed) <= limit {
		return trimmed
	}
	end := limit
	for end > 0 && !utf8.RuneStart(trimmed[end]) {
		end--
	}
	return trimmed[:end] + "...[truncated]"
}

func (r *Runner) logRcloneStageFailure(ctx context.Context, stage string, publicError, cause error) error {
	r.logger.ErrorContext(ctx, "rclone filestore stage failed", "stage", stage, "error", cause)
	return publicError
}

func (r *Runner) logManagedAgentRuntimeStageFailure(ctx context.Context, stage string, publicError, cause error) error {
	r.logger.ErrorContext(ctx, "managed agent runtime stage failed", "stage", stage, "error", cause)
	return publicError
}

// prepareManagedAgentNetworkMetadata 在 Provider Resolve 之前解析受开关约束的
// Session MCP hosts，使 E2B 的创建时网络快照与 proxy 的策略语义一致。
func (r *Runner) prepareManagedAgentNetworkMetadata(ctx context.Context, env db.Environment, work *db.EnvironmentWork) error {
	if r == nil || work == nil || !cloudEnvironment(env) {
		return nil
	}
	policyConfig, err := networkpolicy.ParseConfig(env.Config)
	if err != nil {
		return err
	}
	hosts := []string{}
	if policyConfig.Type == networkpolicy.TypeLimited && policyConfig.AllowMCPServers {
		session, found, err := r.db.GetSessionByUUID(ctx, work.WorkspaceUUID, work.SessionUUID)
		if err != nil {
			return err
		}
		if !found {
			return db.ErrNotFound
		}
		hosts, err = networkpolicy.MCPAllowedHosts(session.AgentSnapshot)
		if err != nil {
			return err
		}
	}
	if hosts == nil {
		hosts = []string{}
	}
	nextMetadata, err := networkpolicy.PatchWorkMetadataMCPAllowedHosts(work.Metadata, hosts)
	if err != nil {
		return err
	}
	if bytes.Equal(work.Metadata, nextMetadata) {
		return nil
	}
	updatedWork, err := r.db.UpdateEnvironmentWorkMetadata(
		ctx,
		work.WorkspaceUUID,
		work.EnvironmentExternalID,
		work.ExternalID,
		nextMetadata,
	)
	if err != nil {
		return err
	}
	*work = updatedWork
	return nil
}

func (r *Runner) resolveRuntimeSkills(ctx context.Context, session db.Session) ([]skillsapi.RuntimeSkill, error) {
	return r.skills.ResolveAgentSnapshot(ctx, session.WorkspaceUUID, session.AgentSnapshot)
}

// replaceRuntimeSkillArchives 使用已解析的不可变 skill archive，完整替换 Managed Agent
// Session 的 /skills Skill Archive Resources。
//
// runtimeSkills 必须已经包含具体 Version UUID 和可信对象元数据；"latest" 会在调用本函数
// 前解析为确定内容。Version UUID 只用于写入时校验，持久化结果是一条 File 快照和引用它的
// /skills/<directory> Resource，不下载、复制或解压 archive。
//
// DB 操作会校验来源、Version UUID、目录、对象大小和 SHA-256。它在同一个事务中锁定 Session
// filesystem 记录及其命名空间，确保固定根目录存在，然后软删除旧 Resource/File 并插入新集合。
// 采用全量替换，是为了让已从 Agent snapshot 移除的 skill 同步消失，并避免读取方或并发的
// 命名空间写入方看到只更新了一部分的视图；软删除则保留历史投影供审计。
//
// 成功时返回 nil，确保固定根目录存在并替换 Skill Archive Resources；catalog 对象仍归 skill
// catalog 所有。runtimeSkills 为空时会清空 archive 子目录，但保留 /skills 根目录。元数据无效、
// Session filesystem 不存在、目录重复，或事务、加锁、写入失败时，函数返回包装后的
// 错误，并回滚整个替换操作。
//
// 示例：
//   - [pdf@v2, sheets@v1] 成功映射为 /skills/pdf 和 /skills/sheets。
//   - [] 会删除所有 skill 投影目录，但保留 /skills。
//   - 两个 skill 同时使用目录 "pdf" 时返回错误，旧视图保持不变。
func (r *Runner) replaceRuntimeSkillArchives(
	ctx context.Context,
	session db.Session,
	runtimeSkills []skillsapi.RuntimeSkill,
) error {
	archives := make([]db.SessionSkillArchiveResourceInput, 0, len(runtimeSkills))
	for _, skill := range runtimeSkills {
		archives = append(archives, db.SessionSkillArchiveResourceInput{
			Source:           skill.Source,
			SkillVersionUUID: skill.VersionUUID,
			Directory:        skill.Directory,
			ArchiveDirectory: skill.ArchiveDirectory,
			S3Bucket:         skill.S3Bucket,
			S3Key:            skill.S3Key,
			SizeBytes:        skill.SizeBytes,
			SHA256:           skill.SHA256,
		})
	}
	if err := r.db.ReplaceSessionSkillArchiveResources(ctx, session.WorkspaceUUID, session.ExternalID, archives); err != nil {
		return fmt.Errorf("replace managed agent Skill Archive Resources: %w", err)
	}
	return nil
}

func cloudEnvironment(env db.Environment) bool {
	var config struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(env.Config, &config); err != nil {
		return false
	}
	return strings.TrimSpace(config.Type) == "cloud"
}

func patchJSONMetadata(raw json.RawMessage, patch map[string]any) (json.RawMessage, error) {
	metadata := map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return nil, err
		}
	}
	for key, value := range patch {
		metadata[key] = value
	}
	return json.Marshal(metadata)
}

func selfHostedEnvironment(env db.Environment) bool {
	var configuration struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(env.Config, &configuration) == nil && configuration.Type == "self_hosted"
}
