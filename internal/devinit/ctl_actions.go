package devinit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
)

var allowedInfraServices = []string{
	"caddy", "e2b-local", "nats", "nats-2", "nats-3", "redis", "minio", "postgres",
}

func RunControl(ctx context.Context, cwd string, opts ControlOptions, out io.Writer) error {
	env, err := resolveControlEnvironment(cwd, opts.Worktree)
	if err != nil {
		return err
	}
	if opts.Resource == "status" || (opts.Resource == "sandbox" && opts.Action == "list") {
		report, err := collectEnvironmentStatus(ctx, env)
		if err != nil {
			return err
		}
		if opts.JSON {
			encoded, err := json.Marshal(report)
			if err != nil {
				return err
			}
			fmt.Fprintln(out, string(encoded))
			return nil
		}
		return WriteControlStatus(report, out)
	}
	started := time.Now()
	targets, signalName, err := dispatchControlAction(ctx, env, opts)
	if err != nil {
		return err
	}
	report := ControlActionReport{
		Worktree:  env.root,
		EnvName:   env.binding.Name,
		Resource:  opts.Resource,
		Action:    opts.Action,
		Signal:    signalName,
		ElapsedMs: time.Since(started).Milliseconds(),
		Targets:   targets,
	}
	if opts.JSON {
		encoded, err := json.Marshal(report)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, string(encoded))
		return nil
	}
	return WriteControlAction(report, out)
}

func dispatchControlAction(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	switch opts.Resource {
	case "server":
		return runServerControl(ctx, env, opts)
	case "worker":
		return runWorkerControl(ctx, env, opts)
	case "tool-worker":
		return runToolWorkerControl(ctx, env, opts)
	case "sandbox":
		return runSandboxControl(ctx, env, opts)
	case "infra":
		return runInfraControl(ctx, env, opts)
	case "llm-provider":
		return runLLMProviderControl(ctx, env, opts)
	default:
		return nil, "", fmt.Errorf("unknown control resource %q", opts.Resource)
	}
}

func effectiveStopTimeout(opts ControlOptions) time.Duration {
	if opts.Timeout > 0 {
		return opts.Timeout
	}
	return defaultStopTimeout
}

func effectiveStartTimeout(opts ControlOptions) time.Duration {
	if opts.Timeout > 0 {
		return opts.Timeout
	}
	return 120 * time.Second
}

func runServerControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	status, err := collectEnvironmentStatus(ctx, env)
	if err != nil {
		return nil, "", err
	}
	indices, err := selectServerTargets(status.Servers, opts)
	if err != nil {
		return nil, "", err
	}
	switch opts.Action {
	case "kill", "stop":
		sig, sigName, sigErr := resolveStopOrKillSignal(opts)
		if sigErr != nil {
			return nil, "", sigErr
		}
		results, stopErr := terminateServerReplicas(ctx, env, status.Servers, indices, sig, effectiveStopTimeout(opts))
		return results, sigName, stopErr
	case "start":
		results, startErr := startServerReplicas(ctx, env, status.Servers, indices, opts, nil)
		return results, "", startErr
	case "restart":
		sig, sigName, sigErr := resolveRestartSignal(opts)
		if sigErr != nil {
			return nil, "", sigErr
		}
		stopped, stopErr := terminateServerReplicas(ctx, env, status.Servers, indices, sig, effectiveStopTimeout(opts))
		if stopErr != nil {
			return nil, "", stopErr
		}
		prevPIDs := mapPreviousPIDs(stopped)
		fresh, statusErr := collectEnvironmentStatus(ctx, env)
		if statusErr != nil {
			return nil, "", statusErr
		}
		results, startErr := startServerReplicas(ctx, env, fresh.Servers, indices, opts, prevPIDs)
		return results, sigName, startErr
	default:
		return nil, "", fmt.Errorf("unsupported server action %q", opts.Action)
	}
}

func selectServerTargets(servers []ServerReplicaStatus, opts ControlOptions) ([]int, error) {
	if opts.All {
		indices := make([]int, len(servers))
		for i, srv := range servers {
			indices[i] = srv.Instance
		}
		return indices, nil
	}
	if opts.Instance > 0 {
		if opts.Instance > len(servers) {
			return nil, fmt.Errorf("server instance %d out of range (1..%d)", opts.Instance, len(servers))
		}
		return []int{opts.Instance}, nil
	}
	if opts.PID > 0 {
		for _, srv := range servers {
			if srv.PID == opts.PID || srv.LauncherPID == opts.PID {
				return []int{srv.Instance}, nil
			}
		}
		return nil, fmt.Errorf("no oma-server replica in this worktree matches pid %d", opts.PID)
	}
	if opts.Port > 0 {
		for _, srv := range servers {
			if srv.Port == opts.Port {
				return []int{srv.Instance}, nil
			}
		}
		return nil, fmt.Errorf("no oma-server replica in this worktree matches port %d", opts.Port)
	}
	if len(servers) == 1 {
		return []int{1}, nil
	}
	return nil, fmt.Errorf("specify --instance <1..%d>, --port <port>, --pid <pid>, or --all", len(servers))
}

func terminateServerReplicas(ctx context.Context, env controlEnvironment, servers []ServerReplicaStatus, indices []int, sig syscall.Signal, timeout time.Duration) ([]ControlTargetResult, error) {
	launcherRefCount := make(map[int]int)
	for _, srv := range servers {
		if srv.LauncherPID > 0 {
			launcherRefCount[srv.LauncherPID]++
		}
	}
	killingSet := make(map[int]bool, len(indices))
	for _, idx := range indices {
		killingSet[idx] = true
	}
	var pidsToAwait []int
	results := make([]ControlTargetResult, 0, len(indices))
	for _, idx := range indices {
		srv := servers[idx-1]
		if srv.LauncherPID > 0 && canKillSharedLauncher(servers, srv.LauncherPID, launcherRefCount[srv.LauncherPID], killingSet) {
			if err := signalVerifiedProcess(ctx, env.root, srv.LauncherPID, sig); err != nil {
				return nil, err
			}
			pidsToAwait = appendUniquePID(pidsToAwait, srv.LauncherPID)
		}
		if srv.PID > 0 {
			if err := signalVerifiedProcess(ctx, env.root, srv.PID, sig); err != nil {
				return nil, err
			}
			pidsToAwait = appendUniquePID(pidsToAwait, srv.PID)
		}
		results = append(results, ControlTargetResult{
			Kind:        "server",
			Instance:    idx,
			PreviousPID: srv.PID,
			Port:        srv.Port,
			State:       "stopped",
		})
	}
	if err := awaitPIDsExited(ctx, env.root, pidsToAwait, timeout); err != nil {
		return nil, err
	}
	return results, nil
}

func canKillSharedLauncher(servers []ServerReplicaStatus, launcherPID, refCount int, killingSet map[int]bool) bool {
	if refCount <= 1 {
		return true
	}
	for _, srv := range servers {
		if srv.LauncherPID == launcherPID && srv.PID > 0 && !killingSet[srv.Instance] {
			return false
		}
	}
	return true
}

func startServerReplicas(ctx context.Context, env controlEnvironment, servers []ServerReplicaStatus, indices []int, opts ControlOptions, prevPIDs map[int]int) ([]ControlTargetResult, error) {
	timeout := effectiveStartTimeout(opts)
	fullClusterStopped := env.bound && len(indices) == len(servers) && allServersStopped(servers)
	results := make([]ControlTargetResult, 0, len(indices))
	builtOnce := opts.ReuseBuild
	for pos, idx := range indices {
		current := servers[idx-1]
		if current.State == "running" && current.Ready {
			results = append(results, ControlTargetResult{
				Kind:        "server",
				Instance:    idx,
				PreviousPID: prevPIDs[idx],
				CurrentPID:  current.PID,
				Port:        current.Port,
				State:       "running",
			})
			continue
		}
		var extraArgs []string
		if env.bound {
			extraArgs = append(extraArgs, strconv.Itoa(idx))
			if fullClusterStopped && pos == 0 && shouldInitServerCluster(env, len(servers), opts) {
				extraArgs = append(extraArgs, "--cluster-init")
			}
			if builtOnce {
				extraArgs = append(extraArgs, "--reuse-build")
			}
		}
		logLabel := fmt.Sprintf("oma-server-%d", idx)
		if err := launchServiceProcess(ctx, env, current.HerdrPane, "restart-server", "claude api server listening", "./scripts/restart-server.sh", logLabel, extraArgs); err != nil {
			return nil, err
		}
		builtOnce = true
		started, err := awaitServerReplicaReady(ctx, env, idx, prevPIDs[idx], timeout, logLabel)
		if err != nil {
			return nil, err
		}
		results = append(results, ControlTargetResult{
			Kind:        "server",
			Instance:    idx,
			PreviousPID: prevPIDs[idx],
			CurrentPID:  started.PID,
			Port:        started.Port,
			State:       started.State,
		})
	}
	return results, nil
}

func allServersStopped(servers []ServerReplicaStatus) bool {
	for _, srv := range servers {
		if srv.PID > 0 {
			return false
		}
	}
	return true
}

func shouldInitServerCluster(env controlEnvironment, replicaCount int, opts ControlOptions) bool {
	if !opts.ReuseBuild || env.state.Runtime == nil || len(env.state.Runtime.APIServerPorts) < replicaCount {
		return true
	}
	for i := 1; i <= replicaCount; i++ {
		cfgPath := filepath.Join(env.root, ".run", "generated", fmt.Sprintf("config.server-%d.yaml", i))
		if _, err := os.Stat(cfgPath); err != nil {
			return true
		}
	}
	return false
}

func awaitServerReplicaReady(ctx context.Context, env controlEnvironment, instance, previousPID int, timeout time.Duration, logLabel string) (ServerReplicaStatus, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status, err := collectEnvironmentStatus(ctx, env)
		if err == nil && instance <= len(status.Servers) {
			srv := status.Servers[instance-1]
			lbOK := !env.bound || status.LBHealthy
			if srv.State == "running" && srv.Ready && srv.PID > 0 && srv.PID != previousPID && lbOK {
				return srv, nil
			}
		}
		select {
		case <-ctx.Done():
			return ServerReplicaStatus{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return ServerReplicaStatus{}, fmt.Errorf("server-%d did not become ready within %s%s", instance, timeout, recentServiceLogSuffix(env, logLabel))
}

func runWorkerControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	return runManagedWorkerControl(ctx, env, opts, false)
}

func runToolWorkerControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	if env.workerMode != "harness" {
		return nil, "", errors.New("tool-worker requires environment_runner.cloud_harness: true")
	}
	return runManagedWorkerControl(ctx, env, opts, true)
}

func runManagedWorkerControl(ctx context.Context, env controlEnvironment, opts ControlOptions, toolWorker bool) ([]ControlTargetResult, string, error) {
	status, err := collectEnvironmentStatus(ctx, env)
	if err != nil {
		return nil, "", err
	}
	list := status.Workers
	if toolWorker {
		list = status.ToolWorkers
	}
	indices, err := selectWorkerTargets(list, opts)
	if err != nil {
		return nil, "", err
	}
	switch opts.Action {
	case "kill", "crash", "stop":
		sig, sigName, sigErr := resolveStopOrKillSignal(opts)
		if sigErr != nil {
			return nil, "", sigErr
		}
		results, stopErr := terminateWorkerReplicas(ctx, env, list, indices, sig, effectiveStopTimeout(opts))
		return results, sigName, stopErr
	case "start":
		results, startErr := startWorkerReplicas(ctx, env, list, indices, opts, nil, toolWorker)
		return results, "", startErr
	case "restart":
		sig, sigName, sigErr := resolveRestartSignal(opts)
		if sigErr != nil {
			return nil, "", sigErr
		}
		stopped, stopErr := terminateWorkerReplicas(ctx, env, list, indices, sig, effectiveStopTimeout(opts))
		if stopErr != nil {
			return nil, "", stopErr
		}
		prevPIDs := mapPreviousPIDs(stopped)
		fresh, statusErr := collectEnvironmentStatus(ctx, env)
		if statusErr != nil {
			return nil, "", statusErr
		}
		freshList := fresh.Workers
		if toolWorker {
			freshList = fresh.ToolWorkers
		}
		results, startErr := startWorkerReplicas(ctx, env, freshList, indices, opts, prevPIDs, toolWorker)
		return results, sigName, startErr
	default:
		return nil, "", fmt.Errorf("unsupported worker action %q", opts.Action)
	}
}

func selectWorkerTargets(workers []WorkerReplicaStatus, opts ControlOptions) ([]int, error) {
	if opts.All {
		indices := make([]int, len(workers))
		for i, wrk := range workers {
			indices[i] = wrk.Instance
		}
		return indices, nil
	}
	if opts.SessionID != "" {
		var matched []int
		for _, wrk := range workers {
			if slices.Contains(wrk.ActiveSessions, opts.SessionID) {
				matched = append(matched, wrk.Instance)
			}
		}
		if len(matched) == 0 {
			return nil, fmt.Errorf("no active worker in this worktree is currently executing session %s", opts.SessionID)
		}
		return matched, nil
	}
	if opts.Instance > 0 {
		if opts.Instance > len(workers) {
			return nil, fmt.Errorf("worker instance %d out of range (1..%d)", opts.Instance, len(workers))
		}
		return []int{opts.Instance}, nil
	}
	if opts.PID > 0 {
		for _, wrk := range workers {
			if wrk.PID == opts.PID || wrk.LauncherPID == opts.PID {
				return []int{wrk.Instance}, nil
			}
		}
		return nil, fmt.Errorf("no worker replica in this worktree matches pid %d", opts.PID)
	}
	if len(workers) == 1 {
		return []int{1}, nil
	}
	return nil, fmt.Errorf("specify --instance <1..%d>, --session <session_id>, --pid <pid>, or --all", len(workers))
}

func terminateWorkerReplicas(ctx context.Context, env controlEnvironment, workers []WorkerReplicaStatus, indices []int, sig syscall.Signal, timeout time.Duration) ([]ControlTargetResult, error) {
	var pidsToAwait []int
	results := make([]ControlTargetResult, 0, len(indices))
	for _, idx := range indices {
		wrk := workers[idx-1]
		if wrk.LauncherPID > 0 {
			if err := signalVerifiedProcess(ctx, env.root, wrk.LauncherPID, sig); err != nil {
				return nil, err
			}
			pidsToAwait = appendUniquePID(pidsToAwait, wrk.LauncherPID)
		}
		if wrk.PID > 0 {
			if err := signalVerifiedProcess(ctx, env.root, wrk.PID, sig); err != nil {
				return nil, err
			}
			pidsToAwait = appendUniquePID(pidsToAwait, wrk.PID)
		}
		results = append(results, ControlTargetResult{
			Kind:        wrk.Kind,
			Instance:    idx,
			PreviousPID: wrk.PID,
			State:       "stopped",
		})
	}
	if err := awaitPIDsExited(ctx, env.root, pidsToAwait, timeout); err != nil {
		return nil, err
	}
	return results, nil
}

func startWorkerReplicas(ctx context.Context, env controlEnvironment, workers []WorkerReplicaStatus, indices []int, opts ControlOptions, prevPIDs map[int]int, toolWorker bool) ([]ControlTargetResult, error) {
	timeout := effectiveStartTimeout(opts)
	results := make([]ControlTargetResult, 0, len(indices))
	builtOnce := opts.ReuseBuild
	for _, idx := range indices {
		current := workers[idx-1]
		if current.State == "running" && current.Ready {
			results = append(results, ControlTargetResult{
				Kind:        current.Kind,
				Instance:    idx,
				PreviousPID: prevPIDs[idx],
				CurrentPID:  current.PID,
				State:       "running",
			})
			continue
		}
		recipe, readyMarker, scriptRel, logLabel, extraArgs := workerLaunchSpec(env, current, idx, builtOnce)
		if err := launchServiceProcess(ctx, env, current.HerdrPane, recipe, readyMarker, scriptRel, logLabel, extraArgs); err != nil {
			return nil, err
		}
		builtOnce = true
		started, err := awaitWorkerReplicaReady(ctx, env, idx, prevPIDs[idx], timeout, logLabel, toolWorker)
		if err != nil {
			return nil, err
		}
		results = append(results, ControlTargetResult{
			Kind:        started.Kind,
			Instance:    idx,
			PreviousPID: prevPIDs[idx],
			CurrentPID:  started.PID,
			State:       started.State,
		})
	}
	if env.workerMode == "harness" && !toolWorker {
		ensureHerdrStatusMonitor(ctx, env)
	}
	return results, nil
}

func ensureHerdrStatusMonitor(ctx context.Context, env controlEnvironment) {
	panes := discoverHerdrPanes(ctx, env.root)
	statusPane := panes["harness-status"]
	if statusPane == "" || !awaitHerdrPaneIdle(ctx, env.root, statusPane, 500*time.Millisecond) {
		return
	}
	parts := []string{"bun", shellQuote(filepath.Join(env.root, "scripts", "harness-status.ts"))}
	hasWorkerPane := false
	for idx := 1; idx <= WorkerReplicaCount; idx++ {
		if wp := panes[fmt.Sprintf("oma-harness-%d", idx)]; wp != "" {
			parts = append(parts, shellQuote(wp))
			hasWorkerPane = true
		}
	}
	if !hasWorkerPane {
		return
	}
	parts = append(parts, shellQuote(env.root))
	_ = exec.CommandContext(ctx, "herdr", "pane", "run", statusPane, strings.Join(parts, " ")).Run()
}

func workerLaunchSpec(env controlEnvironment, wrk WorkerReplicaStatus, idx int, reuseBuild bool) (string, string, string, string, []string) {
	if wrk.Kind == "brain" {
		return "restart-brain", "oma-brain-dsh ready", "./oma-brain-dsh/scripts/restart.sh", "oma-brain", nil
	}
	var extraArgs []string
	if env.bound {
		extraArgs = append(extraArgs, strconv.Itoa(idx))
	}
	if reuseBuild {
		extraArgs = append(extraArgs, "--reuse-build")
	}
	if wrk.Kind == "tool" {
		return "restart-tool-worker", "tool worker ready", "./scripts/restart-tool-worker.sh", fmt.Sprintf("oma-tool-worker-%d", idx), extraArgs
	}
	return "restart-harness", "harness worker ready", "./scripts/restart-harness.sh", fmt.Sprintf("oma-harness-%d", idx), extraArgs
}

func awaitWorkerReplicaReady(ctx context.Context, env controlEnvironment, instance, previousPID int, timeout time.Duration, logLabel string, toolWorker bool) (WorkerReplicaStatus, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status, err := collectEnvironmentStatus(ctx, env)
		if err == nil {
			list := status.Workers
			if toolWorker {
				list = status.ToolWorkers
			}
			if instance <= len(list) {
				wrk := list[instance-1]
				if wrk.State == "running" && wrk.Ready && wrk.PID > 0 && wrk.PID != previousPID {
					return wrk, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return WorkerReplicaStatus{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return WorkerReplicaStatus{}, fmt.Errorf("worker-%d did not become ready within %s%s", instance, timeout, recentServiceLogSuffix(env, logLabel))
}

func launchServiceProcess(ctx context.Context, env controlEnvironment, paneID, recipe, readyMarker, scriptRel, logLabel string, extraArgs []string) error {
	if paneID != "" && awaitHerdrPaneIdle(ctx, env.root, paneID, 5*time.Second) {
		cmdLine := buildHerdrServiceCommand(filepath.Join(env.root, "scripts", "restart-dev.sh"), recipe, readyMarker, extraArgs)
		out, err := exec.CommandContext(ctx, "herdr", "pane", "run", paneID, cmdLine).CombinedOutput()
		if err == nil {
			return nil
		}
		return fmt.Errorf("herdr pane run %s: %s: %w", paneID, strings.TrimSpace(string(out)), err)
	}
	return spawnDetachedService(env, scriptRel, logLabel, extraArgs)
}

func awaitHerdrPaneIdle(ctx context.Context, root, paneID string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		info, ok := readHerdrProcessInfo(ctx, paneID)
		if !ok {
			return false
		}
		procs := info.Result.ProcessInfo.ForegroundProcesses
		shellPID := info.Result.ProcessInfo.ShellPID
		if shellPID > 0 && len(procs) > 0 {
			allShell := true
			hasForeignBusy := false
			for _, fg := range procs {
				if fg.PID == shellPID {
					continue
				}
				allShell = false
				if !serviceDirectory(root, fg.Cwd) || !isKnownControlForeground(root, fg.Cmdline, fg.Argv) {
					hasForeignBusy = true
				}
			}
			if allShell {
				return true
			}
			if hasForeignBusy {
				return false
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func isKnownControlForeground(root, cmdline string, argv []string) bool {
	joined := cmdline
	if joined == "" {
		joined = strings.Join(argv, " ")
	}
	if strings.Contains(joined, "restart-dev.sh --service ") || strings.Contains(joined, "just restart-") {
		return true
	}
	kind, _, _ := classifyControlCommand(root, joined)
	return kind != ""
}

func buildHerdrServiceCommand(restartDevPath, recipe, readyMarker string, extraArgs []string) string {
	parts := []string{"bash", shellQuote(restartDevPath), "--service", shellQuote(recipe), shellQuote(readyMarker), shellQuote(uuid.NewString())}
	for _, arg := range extraArgs {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuote(val string) string {
	return "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}

func spawnDetachedService(env controlEnvironment, scriptRel, logLabel string, extraArgs []string) error {
	logDir := filepath.Join(env.root, "tmp", "dev-ctl")
	if env.bound {
		logDir = filepath.Join(env.layout.StateDir, "ctl")
	}
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(logDir, logLabel+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	args := append([]string{filepath.Join(env.root, scriptRel)}, extraArgs...)
	cmd := exec.Command("bash", args...)
	cmd.Dir = env.root
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return err
	}
	_ = logFile.Close()
	_ = cmd.Process.Release()
	return nil
}

func recentServiceLogSuffix(env controlEnvironment, logLabel string) string {
	logDir := filepath.Join(env.root, "tmp", "dev-ctl")
	if env.bound {
		logDir = filepath.Join(env.layout.StateDir, "ctl")
	}
	raw, err := os.ReadFile(filepath.Join(logDir, logLabel+".log"))
	if err != nil || len(raw) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return "\nrecent output:\n" + strings.Join(lines, "\n")
}

func resolveStopOrKillSignal(opts ControlOptions) (syscall.Signal, string, error) {
	if opts.Action == "stop" {
		if opts.SignalExplicit {
			return ParseControlSignal(opts.Signal, false)
		}
		return syscall.SIGTERM, "TERM", nil
	}
	return ParseControlSignal(opts.Signal, true)
}

func resolveRestartSignal(opts ControlOptions) (syscall.Signal, string, error) {
	if opts.SignalExplicit {
		return ParseControlSignal(opts.Signal, false)
	}
	return syscall.SIGTERM, "TERM", nil
}

func signalVerifiedProcess(ctx context.Context, root string, pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	ok, err := verifyOwnedServicePID(ctx, root, pid)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	handle, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := handle.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func verifyOwnedServicePID(ctx context.Context, root string, pid int) (bool, error) {
	data, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, err
	}
	command := strings.TrimSpace(string(data))
	if !serviceCommand(root, command) && !strings.Contains(command, "restart-dev.sh --service ") {
		return false, nil
	}
	cwd, err := localProcessCwd(ctx, pid)
	if err != nil {
		return false, err
	}
	return serviceDirectory(root, cwd), nil
}

func awaitPIDsExited(ctx context.Context, root string, pids []int, timeout time.Duration) error {
	if len(pids) == 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		stillAlive := false
		for _, pid := range pids {
			alive, err := verifyOwnedServicePID(ctx, root, pid)
			if err != nil {
				return err
			}
			if alive {
				stillAlive = true
				break
			}
		}
		if !stillAlive {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("processes %v did not exit within %s", pids, timeout)
}

func appendUniquePID(pids []int, pid int) []int {
	if pid > 0 && !slices.Contains(pids, pid) {
		return append(pids, pid)
	}
	return pids
}

func mapPreviousPIDs(results []ControlTargetResult) map[int]int {
	mapped := make(map[int]int, len(results))
	for _, res := range results {
		if res.Instance > 0 && res.PreviousPID > 0 {
			mapped[res.Instance] = res.PreviousPID
		}
	}
	return mapped
}

func runInfraControl(ctx context.Context, env controlEnvironment, opts ControlOptions) ([]ControlTargetResult, string, error) {
	if !env.bound {
		return nil, "", fmt.Errorf("infra control requires a bound environment")
	}
	service := opts.Service
	if !slices.Contains(allowedInfraServices, service) {
		return nil, "", fmt.Errorf("unsupported infra service %q (allowed: %s)", service, strings.Join(allowedInfraServices, ", "))
	}
	var composeArgs []string
	var nextState, sigName string
	switch opts.Action {
	case "stop":
		composeArgs = []string{"stop", service}
		nextState = "stopped"
	case "start":
		composeArgs = []string{"up", "--detach", service}
		nextState = "running"
	case "restart":
		composeArgs = []string{"restart", service}
		nextState = "running"
	case "kill":
		_, parsedSig, err := ParseControlSignal(opts.Signal, true)
		if err != nil {
			return nil, "", err
		}
		sigName = parsedSig
		composeArgs = []string{"kill", "-s", "SIG" + parsedSig, service}
		nextState = "exited"
	default:
		return nil, "", fmt.Errorf("unsupported infra action %q", opts.Action)
	}
	out, err := composeCommand(ctx, env.root, env.binding, composeArgs...).CombinedOutput()
	if err != nil {
		return nil, "", fmt.Errorf("compose %s %s: %s: %w", opts.Action, service, strings.TrimSpace(string(out)), err)
	}
	return []ControlTargetResult{{
		Kind:  "infra",
		ID:    service,
		State: nextState,
	}}, sigName, nil
}
