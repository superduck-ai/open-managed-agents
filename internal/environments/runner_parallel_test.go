package environments

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/codes"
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
	kills            []string
	rcloneLaunches   int
	failRcloneConfig error
	onManagerStart   func()
	onManagerCmd     func(context.Context) error
	onRcloneCmd      func(context.Context) error
}

func (*fastPathRecordingProvider) SetTimeout(context.Context, string, time.Duration) error {
	return nil
}
func (*fastPathRecordingProvider) Create(context.Context, db.Environment, *db.EnvironmentWork, e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	panic("unexpected Create call")
}
func (p *fastPathRecordingProvider) Kill(_ context.Context, sandboxID string) error {
	p.mu.Lock()
	p.kills = append(p.kills, sandboxID)
	p.mu.Unlock()
	return nil
}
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
func (p *fastPathRecordingProvider) StartBackgroundCommand(ctx context.Context, _ string, command string, stdin []byte) error {
	p.mu.Lock()
	if strings.Contains(command, rcloneFilestorePath) {
		p.rcloneLaunches++
		onRclone := p.onRcloneCmd
		p.mu.Unlock()
		if onRclone != nil {
			return onRclone(ctx)
		}
		return nil
	}
	p.managerCommands = append(p.managerCommands, command)
	p.managerStdins = append(p.managerStdins, append([]byte(nil), stdin...))
	onStart := p.onManagerStart
	onManager := p.onManagerCmd
	p.mu.Unlock()
	if onManager != nil {
		if err := onManager(ctx); err != nil {
			return err
		}
	}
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

	managerCmd, err := brainSandboxManagerCommand("cse_fast", "/home/user", cfg, nil, nil, "live-sandbox-ingress-token-secret", nil)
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
	prestarted, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-1", false, preparation, existing, prebuilt)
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

		prestarted, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-pkg", true, preparation, existing, prebuilt)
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
		managerCmd, err := brainSandboxManagerCommand("cse_fail", "/home/user", cfg, nil, nil, "token", nil)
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
		_, managerReady, err := runner.runSandboxPreparationStages(ctx, ctx, run, record, "provider-fail", false, preparation, existing, prebuilt)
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

type runnerStubDB struct {
	mu                sync.Mutex
	sandboxState      string
	workState         string
	providerID        string
	pendingUUID       string
	pendingProviderID string
	genericWrites     int
	markRunningWrites int
	retireWrites      int
	readyPollCount    int
	readyPollTimes    []time.Duration
	startedAt         time.Time
	readyCheck        func(poll int, elapsed time.Duration) bool
}

func (s *runnerStubDB) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *runnerStubDB) Driver() driver.Driver                        { return s }
func (*runnerStubDB) Open(string) (driver.Conn, error)               { return nil, errors.New("use OpenDB") }
func (*runnerStubDB) Prepare(string) (driver.Stmt, error)            { return nil, errors.New("unsupported") }
func (*runnerStubDB) Close() error                                   { return nil }
func (*runnerStubDB) Begin() (driver.Tx, error)                      { return runnerStubTx{}, nil }
func (*runnerStubDB) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return runnerStubTx{}, nil
}

type runnerStubTx struct{}

func (runnerStubTx) Commit() error   { return nil }
func (runnerStubTx) Rollback() error { return nil }

type runnerStubRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *runnerStubRows) Columns() []string { return r.cols }
func (r *runnerStubRows) Close() error      { return nil }
func (r *runnerStubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func (s *runnerStubDB) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case strings.Contains(query, "SET state = 'running'") && strings.Contains(query, "FOR UPDATE OF work, sandbox"):
		s.markRunningWrites++
		if s.sandboxState == "creating" && s.workState == "active" {
			s.sandboxState = "running"
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "SET state = 'failed'") && strings.Contains(query, "state = 'creating'"):
		s.retireWrites++
		if s.sandboxState == "creating" {
			s.sandboxState = "failed"
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "UPDATE environment_sandboxes"):
		s.genericWrites++
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

func (s *runnerStubDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case strings.Contains(query, "FOR UPDATE OF s"):
		return &runnerStubRows{cols: []string{"uuid"}, rows: [][]driver.Value{{"ses-uuid"}}}, nil
	case strings.Contains(query, "tool_call_ready_at IS NOT NULL"):
		s.readyPollCount++
		elapsed := time.Since(s.startedAt)
		s.readyPollTimes = append(s.readyPollTimes, elapsed)
		ready := false
		if s.readyCheck != nil {
			ready = s.readyCheck(s.readyPollCount, elapsed)
		}
		return &runnerStubRows{cols: []string{"ready"}, rows: [][]driver.Value{{ready}}}, nil
	case strings.Contains(query, "FROM environment_sandboxes") && strings.Contains(query, "state IN ('creating', 'running', 'stopping')"):
		cols := strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,metadata,last_error,created_at,updated_at,stopped_at", ",")
		if s.pendingUUID == "" {
			return &runnerStubRows{cols: cols}, nil
		}
		now := time.Now().UTC()
		return &runnerStubRows{cols: cols, rows: [][]driver.Value{{
			s.pendingUUID, "envsbx_pending", "org-1", "ws-1", "env-1", "env_1", "work-1", "work_1",
			"e2b", "tpl", s.pendingProviderID, "creating", []byte(`{}`), nil, now, now, nil,
		}}}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

func TestBrainFinalizationForceStopConflictAndCallsWakeup(t *testing.T) {
	t.Run("conflict leaves confirmed stopped untouched and retires only losing attempt", func(t *testing.T) {
		stub := &runnerStubDB{sandboxState: "stopped", workState: "stopped", providerID: "prov-old", pendingUUID: "sbx-new", pendingProviderID: "prov-new"}
		database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
		t.Cleanup(database.Close)
		provider := &fastPathRecordingProvider{}
		cfg := config.Config{}
		cfg.EnvironmentRunner.AgentMode = "brain"
		runner := &Runner{db: database, provider: provider, cfg: cfg, logger: slog.New(slog.DiscardHandler)}
		record := db.EnvironmentSandbox{UUID: "sbx-old", WorkspaceUUID: "ws-1", ExternalID: "envsbx_old"}
		work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "work_1"}
		if err := runner.markSandboxRunningAfterFilesystem(t.Context(), record, "prov-old", true); err != nil {
			t.Fatalf("markSandboxRunningAfterFilesystem() = %v", err)
		}
		if stub.genericWrites != 0 {
			t.Fatalf("genericWrites = %d, want 0 for managed brain sandbox", stub.genericWrites)
		}
		ctx, run := startSandboxRun(t.Context(), work, runnerTriggerLazyMCP)
		prestarted := &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-uuid-1", CodeSessionID: "cse_1", Recovered: true}
		_, err := runner.finalizeManagedAgentSandboxLaunch(ctx, ctx, run, db.Environment{}, record, &work, "prov-old", &managedAgentLaunchPreparation{}, prestarted, prestarted, true)
		run.end(ctx, err)
		if !errors.Is(err, db.ErrInvalidState) {
			t.Fatalf("finalize error = %v, want ErrInvalidState", err)
		}
		if stub.sandboxState != "stopped" || stub.retireWrites != 1 || !slices.Equal(provider.kills, []string{"prov-old"}) {
			t.Fatalf("state=%q retireWrites=%d kills=%v", stub.sandboxState, stub.retireWrites, provider.kills)
		}
	})

	t.Run("successful running commit wakes code session calls subject", func(t *testing.T) {
		_, conn, _ := startRunnerTestNATS(t)
		callsCh := make(chan struct{}, 1)
		sub, err := conn.Subscribe("oma.cs.cs-wake-1.calls", func(*nats.Msg) { callsCh <- struct{}{} })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
		stub := &runnerStubDB{sandboxState: "creating", workState: "active", providerID: "prov-ok"}
		database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
		t.Cleanup(database.Close)
		cfg := config.Config{}
		cfg.EnvironmentRunner.AgentMode = "brain"
		runner := &Runner{db: database, cfg: cfg, notifications: conn, logger: slog.New(slog.DiscardHandler)}
		record := db.EnvironmentSandbox{UUID: "sbx-ok", WorkspaceUUID: "ws-1", ExternalID: "envsbx_ok"}
		ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{}, runnerTriggerLazyMCP)
		err = runner.markBrainSandboxRunning(ctx, run, record, "prov-ok", "cs-wake-1", true, nil)
		run.end(ctx, err)
		if err != nil {
			t.Fatalf("markBrainSandboxRunning() = %v", err)
		}
		select {
		case <-callsCh:
		case <-time.After(time.Second):
			t.Fatal("markBrainSandboxRunning did not emit .calls wakeup")
		}
	})
}

func TestAwaitSandboxToolCallReadyTailWindowAndFlushFallback(t *testing.T) {
	t.Run("catches late readiness in final 1s tail window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stub := &runnerStubDB{
				startedAt: time.Now(),
				readyCheck: func(_ int, elapsed time.Duration) bool {
					return elapsed >= 29*time.Second+800*time.Millisecond
				},
			}
			database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
			defer database.Close()
			runner := &Runner{db: database, logger: slog.New(slog.DiscardHandler)}
			record := db.EnvironmentSandbox{UUID: "sbx-tail", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}
			if err := runner.awaitSandboxToolCallReady(t.Context(), record, nil, false); err != nil {
				t.Fatalf("awaitSandboxToolCallReady() = %v, want nil for 29.8s readiness", err)
			}
		})
	})

	t.Run("executes bounded final read before 30s timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stub := &runnerStubDB{startedAt: time.Now()}
			database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
			defer database.Close()
			runner := &Runner{db: database, logger: slog.New(slog.DiscardHandler)}
			record := db.EnvironmentSandbox{UUID: "sbx-timeout", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}
			err := runner.awaitSandboxToolCallReady(t.Context(), record, nil, false)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want DeadlineExceeded", err)
			}
			stub.mu.Lock()
			times := append([]time.Duration(nil), stub.readyPollTimes...)
			stub.mu.Unlock()
			if len(times) == 0 || times[len(times)-1] < 29*time.Second+900*time.Millisecond || times[len(times)-1] >= 30*time.Second {
				t.Fatalf("final poll time = %v, want inside [29.9s, 30s)", times)
			}
		})
	})

	t.Run("logs and falls back when NATS subscribe or flush fails", func(t *testing.T) {
		_, conn, _ := startRunnerTestNATS(t)
		conn.Close()
		var out bytes.Buffer
		runner := &Runner{notifications: conn, logger: slog.New(slog.NewJSONHandler(&out, nil))}
		sub := runner.beginSandboxToolCallReadyWait(t.Context(), "sbx-closed")
		if sub.readyCh != nil || sub.unsubscribe != nil {
			t.Fatalf("expected empty fallback subscription on closed NATS, got %+v", sub)
		}
		var rec struct {
			Level     string `json:"level"`
			Msg       string `json:"msg"`
			SandboxID string `json:"sandbox_id"`
		}
		if err := json.Unmarshal(out.Bytes(), &rec); err != nil {
			t.Fatalf("unmarshal log: %v (%q)", err, out.String())
		}
		if rec.Level != "WARN" || rec.SandboxID != "sbx-closed" || !strings.Contains(rec.Msg, "sandbox tool call ready") {
			t.Fatalf("unexpected log record: %+v", rec)
		}
	})
}

func TestParallelPreparationSiblingBackgroundCancelAndDetach(t *testing.T) {
	cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
	cfg.EnvironmentRunner.AgentMode = "brain"
	managerCmd, err := brainSandboxManagerCommand("cse_cancel", "/home/user", cfg, nil, nil, "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	prep := &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_cancel"}, WorkDir: "/home/user"}
	existing := &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-cancel", CodeSessionID: "cse_cancel", Recovered: true}
	record := db.EnvironmentSandbox{UUID: "sbx-cancel", WorkspaceUUID: "ws-1", ExternalID: "envsbx_cancel"}

	t.Run("mount failure cancels in-flight manager background start", func(t *testing.T) {
		entered := make(chan struct{})
		provider := &fastPathRecordingProvider{
			failRcloneConfig: errors.New("mount failed"),
			onManagerCmd: func(ctx context.Context) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		runner := &Runner{provider: provider, cfg: cfg, logger: slog.New(slog.DiscardHandler)}
		prebuilt := prebuiltSandboxInputs{
			rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
			managerLaunch: &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-cancel", CodeSessionID: "cse_cancel", Recovered: true, Manager: managerCmd},
		}
		ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "ses_cancel"}, runnerTriggerLazyMCP)
		parentRuntimeCtx, cancelRuntime := context.WithCancel(t.Context())
		defer cancelRuntime()
		done := make(chan error, 1)
		go func() {
			_, _, err := runner.runSandboxPreparationStages(ctx, parentRuntimeCtx, run, record, "prov-c1", false, prep, existing, prebuilt)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, errRcloneConfigWrite) {
				t.Fatalf("err = %v, want errRcloneConfigWrite", err)
			}
		case <-time.After(time.Second):
			t.Fatal("mount failure did not cancel in-flight manager StartBackgroundCommand")
		}
		run.end(ctx, nil)
	})

	t.Run("manager failure cancels in-flight rclone background start", func(t *testing.T) {
		rcloneEntered := make(chan struct{})
		provider := &fastPathRecordingProvider{
			onRcloneCmd: func(ctx context.Context) error {
				close(rcloneEntered)
				<-ctx.Done()
				return ctx.Err()
			},
			onManagerCmd: func(context.Context) error {
				<-rcloneEntered
				return errors.New("manager start failed")
			},
		}
		runner := &Runner{provider: provider, cfg: cfg, logger: slog.New(slog.DiscardHandler)}
		prebuilt := prebuiltSandboxInputs{
			rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
			managerLaunch: &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-cancel", CodeSessionID: "cse_cancel", Recovered: true, Manager: managerCmd},
		}
		ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "ses_cancel"}, runnerTriggerLazyMCP)
		parentRuntimeCtx, cancelRuntime := context.WithCancel(t.Context())
		defer cancelRuntime()
		done := make(chan error, 1)
		go func() {
			_, _, err := runner.runSandboxPreparationStages(ctx, parentRuntimeCtx, run, record, "prov-c2", false, prep, existing, prebuilt)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, errEnvironmentManagerStart) {
				t.Fatalf("err = %v, want errEnvironmentManagerStart", err)
			}
		case <-time.After(time.Second):
			t.Fatal("manager failure did not cancel in-flight rclone StartBackgroundCommand")
		}
		run.end(ctx, nil)
	})

	t.Run("successful handoff detaches stage cancellation from background runtime context", func(t *testing.T) {
		var managerBgCtx, rcloneBgCtx context.Context
		readyCh := make(chan struct{}, 1)
		readyCh <- struct{}{}
		provider := &fastPathRecordingProvider{
			onManagerCmd: func(ctx context.Context) error { managerBgCtx = ctx; return nil },
			onRcloneCmd:  func(ctx context.Context) error { rcloneBgCtx = ctx; return nil },
		}
		runner := &Runner{provider: provider, cfg: cfg, logger: slog.New(slog.DiscardHandler)}
		prebuilt := prebuiltSandboxInputs{
			rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
			managerLaunch: &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-cancel", CodeSessionID: "cse_cancel", Recovered: true, Manager: managerCmd},
			readySub:      &sandboxToolCallReadySubscription{readyCh: readyCh},
		}
		ctx, run := startSandboxRun(t.Context(), db.EnvironmentWork{SessionExternalID: "ses_cancel"}, runnerTriggerLazyMCP)
		parentRuntimeCtx, cancelRuntime := context.WithCancel(t.Context())
		defer cancelRuntime()
		_, managerReady, err := runner.runSandboxPreparationStages(ctx, parentRuntimeCtx, run, record, "prov-c3", false, prep, existing, prebuilt)
		run.end(ctx, err)
		if err != nil || !managerReady {
			t.Fatalf("err=%v managerReady=%t", err, managerReady)
		}
		if managerBgCtx == nil || managerBgCtx.Err() != nil || rcloneBgCtx == nil || rcloneBgCtx.Err() != nil {
			t.Fatalf("background contexts canceled after successful handoff: manager=%v rclone=%v", managerBgCtx.Err(), rcloneBgCtx.Err())
		}
	})
}

func TestParallelReadinessTimeoutEmitsSandboxToolCallsReadySpan(t *testing.T) {
	recorder := telemetrytest.SpanRecorder(t)
	start := len(recorder.Ended())
	stub := &runnerStubDB{startedAt: time.Now()}
	database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
	t.Cleanup(database.Close)
	cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
	cfg.EnvironmentRunner.AgentMode = "brain"
	managerCmd, err := brainSandboxManagerCommand("cse_span", "/home/user", cfg, nil, nil, "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{db: database, provider: &fastPathRecordingProvider{}, cfg: cfg, logger: slog.New(slog.DiscardHandler)}
	record := db.EnvironmentSandbox{UUID: "sbx-span", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_span"}
	prebuilt := prebuiltSandboxInputs{
		rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
		managerLaunch: &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-span", CodeSessionID: "cse_span", Recovered: true, Manager: managerCmd},
		readySub:      &sandboxToolCallReadySubscription{},
	}
	prep := &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_span"}, WorkDir: "/home/user"}
	existing := &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-span", CodeSessionID: "cse_span", Recovered: true}
	timeoutCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	ctx, run := startSandboxRun(timeoutCtx, db.EnvironmentWork{SessionExternalID: "ses_span"}, runnerTriggerLazyMCP)
	_, managerReady, err := runner.runSandboxPreparationStages(ctx, t.Context(), run, record, "prov-span", false, prep, existing, prebuilt)
	run.end(ctx, err)
	if !errors.Is(err, context.DeadlineExceeded) || managerReady {
		t.Fatalf("err=%v managerReady=%t, want DeadlineExceeded and false", err, managerReady)
	}
	if run.stage != "sandbox_tool_calls_ready" {
		t.Fatalf("run.stage = %q, want sandbox_tool_calls_ready", run.stage)
	}
	var foundReady, foundManagerErr bool
	for _, span := range recorder.Ended()[start:] {
		if span.Name() == "oma.runner.sandbox_tool_calls_ready" && span.Status().Code == codes.Error {
			foundReady = true
		}
		if (span.Name() == "oma.runner.manager_start" || span.Name() == "oma.runner.manager_install") && span.Status().Code == codes.Error {
			foundManagerErr = true
		}
	}
	if !foundReady || foundManagerErr {
		t.Fatalf("foundReady=%t foundManagerErr=%t, want true and false", foundReady, foundManagerErr)
	}
}
