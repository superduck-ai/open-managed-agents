package environments

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
)

func TestRunnerParallelStagesRunConcurrently(t *testing.T) {
	recorder := telemetrytest.SpanRecorder(t)
	ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "session"}, runnerTriggerLazyMCP)
	start := len(recorder.Ended())
	var started sync.WaitGroup
	started.Add(2)
	release := make(chan struct{})
	stage := func(context.Context) error {
		started.Done()
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- run.parallel(ctx, []runnerStage{{name: "manager_install", run: stage}, {name: "filestore", run: stage}})
	}()
	started.Wait()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run.end(ctx, nil)
	names := map[string]bool{}
	for _, span := range recorder.Ended()[start:] {
		names[span.Name()] = true
		if span.Name() != "oma.runner.run" && span.Parent().SpanID() != run.span.SpanContext().SpanID() {
			t.Fatalf("%s parent mismatch", span.Name())
		}
	}
	for _, name := range []string{"oma.runner.prepare", "oma.runner.manager_install", "oma.runner.filestore", "oma.runner.run"} {
		if !names[name] {
			t.Fatalf("missing span %s in %v", name, names)
		}
	}
}

func TestRunnerParallelStagesCancelSiblingsAndReportFailedStage(t *testing.T) {
	ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "session"}, runnerTriggerLazyMCP)
	failure := errors.New("manager install failed")
	siblingStarted := make(chan struct{})
	var siblingErr error
	err := run.parallel(ctx, []runnerStage{
		{name: "filestore", run: func(ctx context.Context) error {
			close(siblingStarted)
			<-ctx.Done()
			siblingErr = ctx.Err()
			return siblingErr
		}},
		{name: "manager_install", run: func(context.Context) error {
			<-siblingStarted
			return failure
		}},
	})
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
	if !errors.Is(siblingErr, context.Canceled) {
		t.Fatalf("sibling error = %v", siblingErr)
	}
	if run.stage != "manager_install" {
		t.Fatalf("failed stage = %q", run.stage)
	}
	if ctx.Err() != nil {
		t.Fatal("parallel stages canceled the caller context")
	}
	run.end(ctx, err)
}

type fastPathRecordingProvider struct {
	mu               sync.Mutex
	writePaths       []string
	managerCommands  []string
	managerStdins    [][]byte
	rcloneLaunches   int
	failRcloneConfig error
	onManagerStart   func()
}

func (*fastPathRecordingProvider) SetTimeout(context.Context, string, time.Duration) error {
	return nil
}
func (*fastPathRecordingProvider) Pause(context.Context, string) error { return nil }
func (*fastPathRecordingProvider) Create(context.Context, db.Environment, *db.EnvironmentWork, e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	panic("unexpected Create call")
}
func (*fastPathRecordingProvider) Kill(context.Context, string) error { return nil }
func (*fastPathRecordingProvider) Resolve(db.Environment, *db.EnvironmentWork) (e2bruntime.Resolution, error) {
	panic("unexpected Resolve call")
}
func (p *fastPathRecordingProvider) WriteFileFrom(ctx context.Context, sandboxID, path string, reader io.Reader) error {
	data, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	return p.WriteFile(ctx, sandboxID, path, data)
}
func (p *fastPathRecordingProvider) WriteFile(_ context.Context, _ string, path string, _ []byte) error {
	p.mu.Lock()
	p.writePaths = append(p.writePaths, path)
	failErr := p.failRcloneConfig
	p.mu.Unlock()
	if path == rcloneConfigPath && failErr != nil {
		return failErr
	}
	return nil
}
func (*fastPathRecordingProvider) FileExists(context.Context, string, string) (bool, error) {
	return false, nil
}
func (*fastPathRecordingProvider) RunCommand(context.Context, string, e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	return e2bruntime.CommandResult{}, nil
}
func (p *fastPathRecordingProvider) StartBackgroundCommand(_ context.Context, _ string, command string, stdin []byte) error {
	p.mu.Lock()
	if strings.Contains(command, rcloneFilestorePath) {
		p.rcloneLaunches++
		p.mu.Unlock()
		return nil
	}
	p.managerCommands = append(p.managerCommands, command)
	p.managerStdins = append(p.managerStdins, append([]byte(nil), stdin...))
	onStart := p.onManagerStart
	p.mu.Unlock()
	if onStart != nil {
		onStart()
	}
	return nil
}

type countingTokenCodeSessionRuntime struct {
	handoffCodeSessionRuntime
	tokenCalls atomic.Int32
}

func (r *countingTokenCodeSessionRuntime) SandboxIngressToken(context.Context, db.Session, string, string) (string, error) {
	r.tokenCalls.Add(1)
	return "live-sandbox-ingress-token-secret", nil
}

func startRunnerTestNATS(t *testing.T) (*natsserver.Server, *nats.Conn, uint32) {
	t.Helper()
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("NATS did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	return server, conn, server.NumSubscriptions()
}

func TestFastPathDeliversStartupJSONViaStdinWithoutWritingFile(t *testing.T) {
	server, conn, baseSubs := startRunnerTestNATS(t)
	cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
	cfg.EnvironmentRunner.AgentMode = "brain"
	record := db.EnvironmentSandbox{UUID: "sbx-fast-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_fast_1"}
	provider := &fastPathRecordingProvider{}
	runner := &Runner{
		provider:      provider,
		cfg:           cfg,
		notifications: conn,
		logger:        slog.New(slog.DiscardHandler),
	}
	provider.onManagerStart = func() {
		runner.NotifySandboxToolCallReady(record.UUID)
	}

	managerCmd, err := brainSandboxManagerCommandWithOptions("cse_fast", "/home/user", cfg, nil, nil, "live-sandbox-ingress-token-secret", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	readySub := runner.beginSandboxToolCallReadyWait(t.Context(), record.UUID)
	defer readySub.close()
	if got := server.NumSubscriptions() - baseSubs; got != 1 {
		t.Fatalf("subscriptions after prebuild = %d, want 1", got)
	}

	prebuilt := prebuiltSandboxInputs{
		rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
		managerLaunch: &managedAgentRuntimeLaunch{CodeSessionID: "cse_fast", Recovered: true, Manager: managerCmd},
		readySub:      &readySub,
	}
	preparation := &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_fast"}, WorkDir: "/home/user"}
	existing := &managedAgentRuntimeLaunch{CodeSessionID: "cse_fast", Recovered: true}

	ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "ses_fast"}, runnerTriggerLazyMCP)
	prestarted, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-1", false, false, preparation, existing, prebuilt)
	run.end(ctx, err)
	if err != nil {
		t.Fatalf("runSandboxPreparationStages() error = %v", err)
	}
	if prestarted == nil || !managerReady {
		t.Fatalf("prestarted=%v managerReady=%t, want non-nil and true", prestarted, managerReady)
	}
	if len(provider.managerCommands) != 1 || len(provider.managerStdins) != 1 {
		t.Fatalf("manager launches = %d, want 1", len(provider.managerCommands))
	}
	if !strings.Contains(string(provider.managerStdins[0]), "live-sandbox-ingress-token-secret") {
		t.Fatalf("manager stdin did not receive startup JSON payload: %q", provider.managerStdins[0])
	}
	cmd := provider.managerCommands[0]
	if !strings.Contains(cmd, "export SKIP_GIT_CONFIG=true") || !strings.Contains(cmd, "export RCLONE_RC_SOCKET='/tmp/rclone-mounts/rc.sock'") {
		t.Fatalf("fast path command missing expected flags:\n%s", cmd)
	}
	if strings.Contains(cmd, "oma-em-") || strings.Contains(cmd, "exec 3<") {
		t.Fatalf("fast path command still uses temp file handoff:\n%s", cmd)
	}
	for _, writtenPath := range provider.writePaths {
		if writtenPath != rcloneConfigPath {
			t.Fatalf("unexpected WriteFile path %q on fast path; startup JSON must never be written to disk", writtenPath)
		}
	}
	readySub.close()
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := server.NumSubscriptions() - baseSubs; got != 0 {
		t.Fatalf("live subscriptions after close = %d, want 0", got)
	}
}

func TestBrainPreparationSerialPackagesAndFailedParallelMountCounts(t *testing.T) {
	t.Run("serial package install skips prebuild and launches and subscribes once", func(t *testing.T) {
		server, conn, baseSubs := startRunnerTestNATS(t)
		cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
		cfg.EnvironmentRunner.AgentMode = "brain"
		runtime := &countingTokenCodeSessionRuntime{}
		provider := &fastPathRecordingProvider{}
		runner := &Runner{
			provider:      provider,
			cfg:           cfg,
			codeSessions:  runtime,
			notifications: conn,
			logger:        slog.New(slog.DiscardHandler),
		}
		record := db.EnvironmentSandbox{UUID: "sbx-pkg-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_pkg_1"}
		provider.onManagerStart = func() {
			runner.NotifySandboxToolCallReady(record.UUID)
		}
		work := db.EnvironmentWork{SessionExternalID: "ses_pkg"}
		preparation := &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_pkg"}, WorkDir: "/home/user"}
		existing := &managedAgentRuntimeLaunch{CodeSessionID: "cse_pkg", Recovered: true}

		ctx, run := startSandboxRun(t.Context(), work, runnerTriggerLazyMCP)
		prebuilt, err := runner.prebuildBrainSandboxInputs(ctx, run, db.Environment{}, work, record.UUID, true, preparation, existing)
		if err != nil {
			t.Fatalf("prebuildBrainSandboxInputs() error = %v", err)
		}
		if prebuilt.managerLaunch != nil || prebuilt.readySub != nil || prebuilt.rcloneLaunch != nil {
			t.Fatalf("serial package branch unexpectedly prebuilt inputs: %+v", prebuilt)
		}
		if runtime.tokenCalls.Load() != 0 || server.NumSubscriptions()-baseSubs != 0 {
			t.Fatalf("tokenCalls=%d subs=%d before package install, want 0 and 0", runtime.tokenCalls.Load(), server.NumSubscriptions()-baseSubs)
		}

		prestarted, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-pkg", true, false, preparation, existing, prebuilt)
		if err != nil || prestarted != nil || managerReady {
			t.Fatalf("parallel stage on package branch = (%v, %t, %v), want (nil, false, nil)", prestarted, managerReady, err)
		}
		if len(provider.managerCommands) != 0 {
			t.Fatalf("manager started before package installation: %d", len(provider.managerCommands))
		}

		launch, serialSub, err := runner.ensureStartedManagedAgentLaunch(ctx, ctx, run, db.Environment{}, record, &work, "provider-pkg", preparation, existing, prestarted)
		if err != nil {
			t.Fatalf("ensureStartedManagedAgentLaunch() error = %v", err)
		}
		if serialSub == nil {
			t.Fatal("serial Brain launch did not open ready subscription")
		}
		if runtime.tokenCalls.Load() != 1 || len(provider.managerCommands) != 1 || server.NumSubscriptions()-baseSubs != 1 {
			t.Fatalf("tokenCalls=%d managerLaunches=%d liveSubs=%d, want 1/1/1", runtime.tokenCalls.Load(), len(provider.managerCommands), server.NumSubscriptions()-baseSubs)
		}
		if !strings.Contains(string(provider.managerStdins[0]), "live-sandbox-ingress-token-secret") || launch.CodeSessionID != "cse_pkg" {
			t.Fatalf("serial Brain launch did not pass signed payload via stdin")
		}
		if err := runner.awaitSandboxToolCallReady(ctx, record, serialSub, false); err != nil {
			t.Fatalf("awaitSandboxToolCallReady() error = %v", err)
		}
		serialSub.close()
		run.end(ctx, nil)
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := server.NumSubscriptions() - baseSubs; got != 0 {
			t.Fatalf("live subscriptions after serial branch = %d, want 0", got)
		}
	})

	t.Run("failed parallel mount bounds launches and closes live subscription", func(t *testing.T) {
		server, conn, baseSubs := startRunnerTestNATS(t)
		cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
		cfg.EnvironmentRunner.AgentMode = "brain"
		provider := &fastPathRecordingProvider{failRcloneConfig: errors.New("mount write failed")}
		runner := &Runner{
			provider:      provider,
			cfg:           cfg,
			notifications: conn,
			logger:        slog.New(slog.DiscardHandler),
		}
		record := db.EnvironmentSandbox{UUID: "sbx-fail-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_fail_1"}
		managerCmd, err := brainSandboxManagerCommandWithOptions("cse_fail", "/home/user", cfg, nil, nil, "token", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		readySub := runner.beginSandboxToolCallReadyWait(t.Context(), record.UUID)
		if got := server.NumSubscriptions() - baseSubs; got != 1 {
			t.Fatalf("live subscriptions before parallel stage = %d, want 1", got)
		}
		prebuilt := prebuiltSandboxInputs{
			rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
			managerLaunch: &managedAgentRuntimeLaunch{CodeSessionID: "cse_fail", Recovered: true, Manager: managerCmd},
			readySub:      &readySub,
		}
		preparation := &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_fail"}, WorkDir: "/home/user"}
		existing := &managedAgentRuntimeLaunch{CodeSessionID: "cse_fail", Recovered: true}

		ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "ses_fail"}, runnerTriggerLazyMCP)
		_, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-fail", false, false, preparation, existing, prebuilt)
		readySub.close()
		run.end(ctx, err)
		if err == nil {
			t.Fatal("expected parallel mount failure")
		}
		if managerReady {
			t.Fatal("managerReady = true after failed parallel mount")
		}
		if len(provider.managerCommands) > 1 {
			t.Fatalf("manager launches = %d, want <= 1", len(provider.managerCommands))
		}
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
		if got := server.NumSubscriptions() - baseSubs; got != 0 {
			t.Fatalf("live subscriptions after failed parallel mount = %d, want 0", got)
		}
	})
}
