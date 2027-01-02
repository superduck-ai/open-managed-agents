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
	rcloneTestProvider
	mu               sync.Mutex
	writePaths       []string
	managerCommands  []string
	managerStdins    [][]byte
	kills            []string
	failRcloneConfig error
	onManagerCmd     func(context.Context) error
	onRcloneCmd      func(context.Context) error
}

func (p *fastPathRecordingProvider) Kill(_ context.Context, sandboxID string) error {
	p.mu.Lock()
	p.kills = append(p.kills, sandboxID)
	p.mu.Unlock()
	return nil
}
func (p *fastPathRecordingProvider) Pause(context.Context, string) error { return nil }

func (p *fastPathRecordingProvider) RunCommand(ctx context.Context, sandboxID string, req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rcloneTestProvider.RunCommand(ctx, sandboxID, req)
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

func (p *fastPathRecordingProvider) StartBackgroundCommand(ctx context.Context, _ string, command string, stdin []byte) error {
	p.mu.Lock()
	if strings.Contains(command, rcloneFilestorePath) {
		onRclone := p.onRcloneCmd
		p.mu.Unlock()
		if onRclone != nil {
			return onRclone(ctx)
		}
		return nil
	}
	p.managerCommands = append(p.managerCommands, command)
	p.managerStdins = append(p.managerStdins, append([]byte(nil), stdin...))
	onManager := p.onManagerCmd
	p.mu.Unlock()
	if onManager != nil {
		return onManager(ctx)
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

type brainParallelFixture struct {
	runner   *Runner
	record   db.EnvironmentSandbox
	work     db.EnvironmentWork
	prep     *managedAgentLaunchPreparation
	existing *managedAgentRuntimeLaunch
	prebuilt prebuiltSandboxInputs
}

func newBrainParallelFixture(t *testing.T, id string, provider *fastPathRecordingProvider, conn *nats.Conn, database *db.DB) brainParallelFixture {
	t.Helper()
	cfg := config.Config{CodeSession: config.CodeSessionConfig{SandboxAPIBaseURL: "http://sandbox.example"}}
	cfg.EnvironmentRunner.AgentMode = "brain"
	managerCmd, err := brainSandboxManagerCommandWithOptions("cse_"+id, "/home/user", cfg, nil, nil, "live-sandbox-ingress-token-secret", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	runner := &Runner{db: database, provider: provider, cfg: cfg, notifications: conn, logger: slog.New(slog.DiscardHandler)}
	existing := &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-" + id, CodeSessionID: "cse_" + id, Recovered: true}
	return brainParallelFixture{
		runner:   runner,
		record:   db.EnvironmentSandbox{UUID: "sbx-" + id, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_" + id},
		work:     db.EnvironmentWork{UUID: "work-" + id, OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionExternalID: "ses_" + id, ExternalID: "work_" + id},
		prep:     &managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_" + id}, WorkDir: "/home/user"},
		existing: existing,
		prebuilt: prebuiltSandboxInputs{
			rcloneLaunch:  &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)},
			managerLaunch: &managedAgentRuntimeLaunch{CodeSessionUUID: "cs-" + id, CodeSessionID: "cse_" + id, Recovered: true, Manager: managerCmd},
		},
	}
}

func TestFastPathDeliversStartupJSONViaStdinWithoutWritingFile(t *testing.T) {
	server, conn, baseSubs := startRunnerTestNATS(t)
	provider := &fastPathRecordingProvider{}
	fx := newBrainParallelFixture(t, "fast", provider, conn, nil)
	provider.onManagerCmd = func(context.Context) error {
		return conn.Publish("oma.sbx."+fx.record.UUID+".ready", nil)
	}
	fx.prebuilt.readySub = fx.runner.beginSandboxToolCallReadyWait(t.Context(), fx.record.UUID)
	defer fx.prebuilt.readySub.close()
	if got := server.NumSubscriptions() - baseSubs; got != 1 {
		t.Fatalf("subscriptions after prebuild = %d, want 1", got)
	}

	ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
	prestarted, managerReady, err := fx.runner.runSandboxPreparationStages(ctx, ctx, run, fx.record, "provider-1", false, fx.prep, fx.existing, fx.prebuilt)
	run.end(ctx, err)
	if err != nil || prestarted == nil || !managerReady {
		t.Fatalf("runSandboxPreparationStages() = (%v, %t, %v), want ready", prestarted, managerReady, err)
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
			t.Fatalf("unexpected WriteFile path %q on fast path", writtenPath)
		}
	}
	fx.prebuilt.readySub.close()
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
		runtime := &countingTokenCodeSessionRuntime{}
		provider := &fastPathRecordingProvider{}
		fx := newBrainParallelFixture(t, "pkg", provider, conn, nil)
		fx.runner.codeSessions = runtime
		provider.onManagerCmd = func(context.Context) error {
			return conn.Publish("oma.sbx."+fx.record.UUID+".ready", nil)
		}

		ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
		prebuilt, err := fx.runner.prebuildBrainSandboxInputs(ctx, run, db.Environment{}, fx.work, fx.record.UUID, true, fx.prep, fx.existing)
		if err != nil || prebuilt.managerLaunch != nil || prebuilt.readySub.readyCh != nil || prebuilt.rcloneLaunch != nil {
			t.Fatalf("serial package branch prebuild = (%+v, %v), want empty", prebuilt, err)
		}
		if runtime.tokenCalls.Load() != 0 || server.NumSubscriptions()-baseSubs != 0 {
			t.Fatalf("tokenCalls=%d subs=%d before package install, want 0/0", runtime.tokenCalls.Load(), server.NumSubscriptions()-baseSubs)
		}

		prestarted, managerReady, err := fx.runner.runSandboxPreparationStages(ctx, ctx, run, fx.record, "provider-pkg", true, fx.prep, fx.existing, prebuilt)
		if err != nil || prestarted != nil || managerReady || len(provider.managerCommands) != 0 {
			t.Fatalf("parallel stage on package branch = (%v, %t, %v, launches=%d)", prestarted, managerReady, err, len(provider.managerCommands))
		}

		launch, serialSub, err := fx.runner.ensureStartedManagedAgentLaunch(ctx, ctx, run, db.Environment{}, fx.record, &fx.work, "provider-pkg", fx.prep, fx.existing, prestarted)
		if err != nil || serialSub.readyCh == nil {
			t.Fatalf("ensureStartedManagedAgentLaunch() = (%+v, sub=%v, %v)", launch, serialSub.readyCh != nil, err)
		}
		if runtime.tokenCalls.Load() != 1 || len(provider.managerCommands) != 1 || server.NumSubscriptions()-baseSubs != 1 {
			t.Fatalf("tokenCalls=%d managerLaunches=%d liveSubs=%d, want 1/1/1", runtime.tokenCalls.Load(), len(provider.managerCommands), server.NumSubscriptions()-baseSubs)
		}
		if !strings.Contains(string(provider.managerStdins[0]), "live-sandbox-ingress-token-secret") || launch.CodeSessionID != "cse_pkg" {
			t.Fatalf("serial Brain launch did not pass signed payload via stdin")
		}
		if err := fx.runner.awaitSandboxToolCallReady(ctx, fx.record, serialSub, false); err != nil {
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
		provider := &fastPathRecordingProvider{failRcloneConfig: errors.New("mount write failed")}
		fx := newBrainParallelFixture(t, "fail", provider, conn, nil)
		fx.prebuilt.readySub = fx.runner.beginSandboxToolCallReadyWait(t.Context(), fx.record.UUID)
		if got := server.NumSubscriptions() - baseSubs; got != 1 {
			t.Fatalf("live subscriptions before parallel stage = %d, want 1", got)
		}

		ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
		_, managerReady, err := fx.runner.runSandboxPreparationStages(ctx, ctx, run, fx.record, "provider-fail", false, fx.prep, fx.existing, fx.prebuilt)
		fx.prebuilt.readySub.close()
		run.end(ctx, err)
		if err == nil || managerReady || len(provider.managerCommands) > 1 {
			t.Fatalf("err=%v managerReady=%t launches=%d", err, managerReady, len(provider.managerCommands))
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
	pendingUUID       string
	pendingProviderID string
	pendingErr        error
	genericWrites     int
	retireWrites      int
	stopWorkWrites    int
	lockAttempts      int
	lockOwnerErr      func(attempt int) error
	readyPollCount    int
	readyPollTimes    []time.Duration
	startedAt         time.Time
	readyCheck        func(poll int, elapsed time.Duration) bool
}

func newStubRunnerDB(t *testing.T, stub *runnerStubDB) *db.DB {
	t.Helper()
	database := db.NewWithSQLDB(sql.OpenDB(stub), nil)
	t.Cleanup(database.Close)
	return database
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
	case strings.Contains(query, "SET state = 'failed'") && strings.Contains(query, "state IN ('creating', 'running')"):
		if s.sandboxState == "creating" || s.sandboxState == "running" {
			s.sandboxState = "failed"
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	case strings.Contains(query, "UPDATE environment_work") && strings.Contains(query, "state = 'queued'"):
		if s.workState == "active" {
			s.workState = "queued"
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
		s.lockAttempts++
		if s.lockOwnerErr != nil {
			if err := s.lockOwnerErr(s.lockAttempts); err != nil {
				return nil, err
			}
		}
		return &runnerStubRows{cols: []string{"uuid"}, rows: [][]driver.Value{{"ses-uuid"}}}, nil
	case strings.Contains(query, "tool_call_ready_at IS NOT NULL"):
		s.readyPollCount++
		elapsed := time.Since(s.startedAt)
		s.readyPollTimes = append(s.readyPollTimes, elapsed)
		ready := s.readyCheck != nil && s.readyCheck(s.readyPollCount, elapsed)
		return &runnerStubRows{cols: []string{"ready"}, rows: [][]driver.Value{{ready}}}, nil
	case strings.Contains(query, "SET state = 'running'") && strings.Contains(query, "FOR UPDATE OF work, sandbox"):
		cols := []string{"state", "prev_state", "prev_phase_state", "prev_phase_started_at", "prev_lease_expires_at", "prev_port_protected_until", "db_now"}
		if s.sandboxState == "creating" && s.workState == "active" {
			s.sandboxState = "running"
			now := time.Now().UTC()
			return &runnerStubRows{cols: cols, rows: [][]driver.Value{{"running", "creating", "preparing", now, nil, nil, now}}}, nil
		}
		return &runnerStubRows{cols: cols}, nil
	case strings.Contains(query, "FROM environment_sandboxes") && strings.Contains(query, "state IN ('creating', 'running', 'paused', 'stopping')"):
		if s.pendingErr != nil {
			return nil, s.pendingErr
		}
		cols := strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,work_uuid,work_external_id,provider,template,provider_sandbox_id,state,stop_reason,metadata,last_error,phase_state,phase_started_at,lease_expires_at,port_protected_until,created_at,updated_at,stopped_at,pause_pending", ",")
		if s.pendingUUID == "" {
			return &runnerStubRows{cols: cols}, nil
		}
		now := time.Now().UTC()
		return &runnerStubRows{cols: cols, rows: [][]driver.Value{{
			s.pendingUUID, "envsbx_pending", "org-1", "ws-1", "env-1", "env_1", "work-1", "work_1",
			"e2b", "tpl", s.pendingProviderID, "creating", nil, []byte(`{}`), nil, "preparing", now, nil, nil, now, now, nil, false,
		}}}, nil
	case strings.Contains(query, "UPDATE environment_work") && strings.Contains(query, "RETURNING"):
		s.stopWorkWrites++
		s.workState = "stopped"
		return s.workRow(), nil
	case strings.Contains(query, "FROM environment_work"):
		return s.workRow(), nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

func (s *runnerStubDB) workRow() *runnerStubRows {
	cols := strings.Split("uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,session_uuid,session_external_id,metadata,secret,state,claimed_by_worker_id,claim_expires_at,acknowledged_at,started_at,latest_heartbeat_at,heartbeat_ttl_seconds,stop_requested_at,stopped_at,created_at,updated_at,deleted_at,queued_at,trace_parent", ",")
	now := time.Now().UTC()
	return &runnerStubRows{cols: cols, rows: [][]driver.Value{{
		"work-1", "work_1", "org-1", "ws-1", "env-1", "env_1", "ses-uuid", "ses_1",
		[]byte(`{}`), "sec", s.workState, nil, nil, nil, nil, nil, nil, nil, nil, now, now, nil, nil, nil,
	}}}
}

func TestBrainFinalizationForceStopConflictAndCallsWakeup(t *testing.T) {
	for _, tc := range []struct {
		name, initState, wantState string
		pendingErr                 error
		wantKills                  []string
	}{
		{"confirmed stopped skips redundant kill", "stopped", "stopped", nil, nil},
		{"creating attempt with stopped work retires and kills", "creating", "failed", nil, []string{"prov-old"}},
		{"pending lookup error fails closed without kill", "creating", "failed", errors.New("db unavailable"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &runnerStubDB{sandboxState: tc.initState, workState: "stopped", pendingUUID: "sbx-new", pendingProviderID: "prov-new", pendingErr: tc.pendingErr}
			provider := &fastPathRecordingProvider{}
			fx := newBrainParallelFixture(t, "old", provider, nil, newStubRunnerDB(t, stub))
			ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
			_, _, err := fx.runner.finalizeCreatedSandbox(ctx, ctx, run, db.Environment{}, fx.record, &fx.work, "prov-old", fx.prep, fx.existing, fx.existing, true, func() time.Time { return time.Now().UTC() })
			run.end(ctx, err)
			if stub.genericWrites != 0 || !errors.Is(err, db.ErrInvalidState) || stub.sandboxState != tc.wantState || stub.retireWrites != 1 || !slices.Equal(provider.kills, tc.wantKills) {
				t.Fatalf("genericWrites=%d err=%v state=%q retireWrites=%d kills=%v", stub.genericWrites, err, stub.sandboxState, stub.retireWrites, provider.kills)
			}
		})
	}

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
		stub := &runnerStubDB{sandboxState: "creating", workState: "active"}
		fx := newBrainParallelFixture(t, "ok", &fastPathRecordingProvider{}, conn, newStubRunnerDB(t, stub))
		ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
		_, err = fx.runner.markBrainSandboxRunningWithLease(ctx, run, fx.record, "prov-ok", "cs-wake-1", true, sandboxToolCallReadySubscription{}, nil)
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
				startedAt:  time.Now(),
				readyCheck: func(_ int, elapsed time.Duration) bool { return elapsed >= 29*time.Second+800*time.Millisecond },
			}
			runner := &Runner{db: newStubRunnerDB(t, stub), logger: slog.New(slog.DiscardHandler)}
			record := db.EnvironmentSandbox{UUID: "sbx-tail", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}
			if err := runner.awaitSandboxToolCallReady(t.Context(), record, sandboxToolCallReadySubscription{}, false); err != nil {
				t.Fatalf("awaitSandboxToolCallReady() = %v, want nil for 29.8s readiness", err)
			}
		})
	})

	t.Run("executes bounded final read before 30s timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stub := &runnerStubDB{startedAt: time.Now()}
			runner := &Runner{db: newStubRunnerDB(t, stub), logger: slog.New(slog.DiscardHandler)}
			record := db.EnvironmentSandbox{UUID: "sbx-timeout", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1"}
			if err := runner.awaitSandboxToolCallReady(t.Context(), record, sandboxToolCallReadySubscription{}, false); !errors.Is(err, context.DeadlineExceeded) {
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

	t.Run("slow negative read crossing into reserve issues one final read", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			readyAt     time.Duration
			wantErr     error
			wantReserve int
		}{
			{name: "catches readiness committed during slow read", readyAt: 29800 * time.Millisecond, wantReserve: 1},
			{name: "does not busy spin when still not ready", readyAt: time.Hour, wantErr: context.DeadlineExceeded, wantReserve: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					stub := &runnerStubDB{
						startedAt: time.Now(),
						readyCheck: func(_ int, elapsed time.Duration) bool {
							if elapsed == 29700*time.Millisecond {
								time.Sleep(277 * time.Millisecond)
							}
							return elapsed >= tc.readyAt
						},
					}
					runner := &Runner{db: newStubRunnerDB(t, stub), logger: slog.New(slog.DiscardHandler)}
					err := runner.awaitSandboxToolCallReady(t.Context(), db.EnvironmentSandbox{UUID: "sbx-slow-tail"}, sandboxToolCallReadySubscription{}, false)
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					stub.mu.Lock()
					var reserveReads int
					for _, elapsed := range stub.readyPollTimes {
						if elapsed >= sandboxToolCallReadyTimeout-sandboxToolCallReadyFinalReadReserve {
							reserveReads++
						}
					}
					stub.mu.Unlock()
					if reserveReads != tc.wantReserve {
						t.Fatalf("reserve reads = %d, want %d", reserveReads, tc.wantReserve)
					}
				})
			})
		}
	})

	t.Run("slow initial read crossing into reserve issues one final read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			stub := &runnerStubDB{
				startedAt: time.Now(),
				readyCheck: func(poll int, elapsed time.Duration) bool {
					if poll == 1 {
						time.Sleep(180 * time.Millisecond)
						return false
					}
					return elapsed >= 180*time.Millisecond
				},
			}
			runner := &Runner{db: newStubRunnerDB(t, stub), logger: slog.New(slog.DiscardHandler)}
			if err := runner.awaitSandboxToolCallReady(ctx, db.EnvironmentSandbox{UUID: "sbx-slow-init"}, sandboxToolCallReadySubscription{}, true); err != nil {
				t.Fatalf("awaitSandboxToolCallReady() = %v, want nil", err)
			}
			if stub.readyPollCount != 2 {
				t.Fatalf("readyPollCount = %d, want 2", stub.readyPollCount)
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
	for _, tc := range []struct {
		name          string
		provider      func() *fastPathRecordingProvider
		withArtifacts bool
		wantErr       error
		wantStage     string
	}{
		{
			name: "mount failure cancels in-flight manager background start",
			provider: func() *fastPathRecordingProvider {
				managerEntered := make(chan struct{})
				return &fastPathRecordingProvider{
					onRcloneCmd: func(context.Context) error {
						<-managerEntered
						return errors.New("mount failed")
					},
					onManagerCmd: func(ctx context.Context) error {
						close(managerEntered)
						<-ctx.Done()
						return ctx.Err()
					},
				}
			},
			wantErr:   errRcloneProcessStart,
			wantStage: "filestore",
		},
		{
			name: "mount config failure beats blocked manager stage attribution",
			provider: func() *fastPathRecordingProvider {
				return &fastPathRecordingProvider{
					failRcloneConfig: errors.New("mount failed"),
					onManagerCmd:     func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				}
			},
			wantErr:   errRcloneConfigWrite,
			wantStage: "filestore",
		},
		{
			name: "manager failure cancels in-flight rclone background start",
			provider: func() *fastPathRecordingProvider {
				rcloneEntered := make(chan struct{})
				return &fastPathRecordingProvider{
					onRcloneCmd:  func(ctx context.Context) error { close(rcloneEntered); <-ctx.Done(); return ctx.Err() },
					onManagerCmd: func(context.Context) error { <-rcloneEntered; return errors.New("manager start failed") },
				}
			},
			wantErr:   errEnvironmentManagerStart,
			wantStage: "manager_start",
		},
		{
			name: "manager start failure after artifact check attributes to manager_start",
			provider: func() *fastPathRecordingProvider {
				return &fastPathRecordingProvider{
					rcloneTestProvider: rcloneTestProvider{runResult: e2bruntime.CommandResult{Stdout: []byte("environment-manager 1.0.0\n")}},
					onManagerCmd:       func(context.Context) error { return errors.New("manager start failed") },
				}
			},
			withArtifacts: true,
			wantErr:       errEnvironmentManagerStart,
			wantStage:     "manager_start",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newBrainParallelFixture(t, "cancel", tc.provider(), nil, nil)
			if tc.withArtifacts {
				fx.runner.managerArtifacts = &managerArtifactSource{cfg: config.EnvironmentManagerArtifactConfig{Version: "1.0.0"}}
			}
			ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
			parentRuntimeCtx, cancelRuntime := context.WithCancel(t.Context())
			defer cancelRuntime()
			done := make(chan error, 1)
			go func() {
				_, _, err := fx.runner.runSandboxPreparationStages(ctx, parentRuntimeCtx, run, fx.record, "prov-c", false, fx.prep, fx.existing, fx.prebuilt)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, tc.wantErr) || run.stage != tc.wantStage {
					t.Fatalf("err = %v stage = %q, want %v and %q", err, run.stage, tc.wantErr, tc.wantStage)
				}
			case <-time.After(time.Second):
				t.Fatalf("%s stalled instead of canceling sibling", tc.name)
			}
			run.end(ctx, nil)
		})
	}

	t.Run("successful handoff detaches stage cancellation from background runtime context", func(t *testing.T) {
		var managerBgCtx, rcloneBgCtx context.Context
		readyCh := make(chan struct{}, 1)
		readyCh <- struct{}{}
		provider := &fastPathRecordingProvider{
			onManagerCmd: func(ctx context.Context) error { managerBgCtx = ctx; return nil },
			onRcloneCmd:  func(ctx context.Context) error { rcloneBgCtx = ctx; return nil },
		}
		fx := newBrainParallelFixture(t, "detach", provider, nil, nil)
		fx.prebuilt.readySub = sandboxToolCallReadySubscription{readyCh: readyCh}
		ctx, run := startSandboxRun(t.Context(), fx.work, runnerTriggerLazyMCP)
		parentRuntimeCtx, cancelRuntime := context.WithCancel(t.Context())
		defer cancelRuntime()
		_, managerReady, err := fx.runner.runSandboxPreparationStages(ctx, parentRuntimeCtx, run, fx.record, "prov-c3", false, fx.prep, fx.existing, fx.prebuilt)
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
	fx := newBrainParallelFixture(t, "span", &fastPathRecordingProvider{}, nil, newStubRunnerDB(t, stub))
	timeoutCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()
	ctx, run := startSandboxRun(timeoutCtx, fx.work, runnerTriggerLazyMCP)
	_, managerReady, err := fx.runner.runSandboxPreparationStages(ctx, t.Context(), run, fx.record, "prov-span", false, fx.prep, fx.existing, fx.prebuilt)
	run.end(ctx, err)
	if !errors.Is(err, context.DeadlineExceeded) || managerReady || run.stage != "sandbox_tool_calls_ready" {
		t.Fatalf("err=%v managerReady=%t stage=%q", err, managerReady, run.stage)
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

func TestFailCreatedSandboxTransactionErrorHandling(t *testing.T) {
	for _, tc := range []struct {
		name             string
		bindState        sandboxBindState
		lockErr          func(attempt int) error
		wantLockAttempts int
		wantSandboxState string
		wantWorkState    string
		wantKills        []string
	}{
		{
			name: "transient deadline retries and commits",
			lockErr: func(attempt int) error {
				if attempt == 1 {
					return context.DeadlineExceeded
				}
				return nil
			},
			wantLockAttempts: 2, wantSandboxState: "failed", wantWorkState: "queued", wantKills: []string{"prov-tx"},
		},
		{
			name:             "persistent transaction error skips work stop and provider kill",
			lockErr:          func(int) error { return context.DeadlineExceeded },
			wantLockAttempts: sandboxFailCleanupAttempts, wantSandboxState: "creating", wantWorkState: "active",
		},
		{
			name:             "confirmed unbound persistent error kills orphan without touching db",
			bindState:        sandboxBindConfirmedUnbound,
			lockErr:          func(int) error { return context.DeadlineExceeded },
			wantLockAttempts: sandboxFailCleanupAttempts, wantSandboxState: "creating", wantWorkState: "active", wantKills: []string{"prov-tx"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &runnerStubDB{
				sandboxState: "creating", workState: "active",
				pendingUUID: "sbx-tx", pendingProviderID: "prov-tx", lockOwnerErr: tc.lockErr,
			}
			provider := &fastPathRecordingProvider{}
			runner := &Runner{db: newStubRunnerDB(t, stub), provider: provider, logger: slog.New(slog.DiscardHandler), failCleanupBudget: 50 * time.Millisecond}
			record := db.EnvironmentSandbox{UUID: "sbx-tx", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", ExternalID: "envsbx_tx"}
			work := db.EnvironmentWork{UUID: "work-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentExternalID: "env_1", ExternalID: "work_1", State: "active"}
			if stopped := runner.failCreatedSandboxAttempt(t.Context(), record, &work, "prov-tx", errors.New("mount failed"), tc.bindState); stopped {
				t.Fatal("failCreatedSandboxAttempt() = true, want false")
			}
			if stub.lockAttempts != tc.wantLockAttempts || stub.sandboxState != tc.wantSandboxState || stub.workState != tc.wantWorkState || stub.stopWorkWrites != 0 || stub.genericWrites != 0 || !slices.Equal(provider.kills, tc.wantKills) {
				t.Fatalf("attempts=%d sandbox=%q work=%q stopWork=%d generic=%d kills=%v", stub.lockAttempts, stub.sandboxState, stub.workState, stub.stopWorkWrites, stub.genericWrites, provider.kills)
			}
		})
	}
}
