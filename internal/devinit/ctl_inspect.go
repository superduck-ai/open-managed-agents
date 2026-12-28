package devinit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

type controlEnvironment struct {
	root       string
	bound      bool
	binding    EnvBinding
	layout     Layout
	state      State
	configPath string
	workerMode string
}

type discoveredProcess struct {
	pid        int
	ppid       int
	command    string
	kind       string
	instance   int
	stateFile  string
	listenPort int
}

type herdrPaneRecord struct {
	PaneID        string `json:"pane_id"`
	Label         string `json:"label"`
	Cwd           string `json:"cwd"`
	ForegroundCwd string `json:"foreground_cwd"`
}

type herdrWorkspaceListResponse struct {
	Result struct {
		Workspaces []struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspaces"`
	} `json:"result"`
}

type herdrPaneListResponse struct {
	Result struct {
		Panes []herdrPaneRecord `json:"panes"`
	} `json:"result"`
}

type herdrProcessInfoResponse struct {
	Result struct {
		ProcessInfo struct {
			ShellPID            int `json:"shell_pid"`
			ForegroundProcesses []struct {
				PID     int      `json:"pid"`
				Name    string   `json:"name"`
				Cwd     string   `json:"cwd"`
				Cmdline string   `json:"cmdline"`
				Argv    []string `json:"argv"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	} `json:"result"`
}

func resolveControlEnvironment(cwd, targetWorktree string) (controlEnvironment, error) {
	target := cwd
	if trimmed := strings.TrimSpace(targetWorktree); trimmed != "" {
		absTarget, err := filepath.Abs(trimmed)
		if err != nil {
			return controlEnvironment{}, err
		}
		target = absTarget
	}
	root, err := filepathEvalSymlinks(target)
	if err != nil {
		return controlEnvironment{}, err
	}
	env := controlEnvironment{
		root:       root,
		configPath: baseConfigPath(root),
		workerMode: "brain",
	}
	binding, found, err := LoadBinding(envFilePath(root))
	if err != nil {
		return controlEnvironment{}, err
	}
	if !found {
		env.workerMode = detectWorkerMode(env.configPath)
		return env, nil
	}
	if err := verifyBoundControlRegistry(root, binding); err != nil {
		return controlEnvironment{}, err
	}
	layout, err := NewLayout(binding, root)
	if err != nil {
		return controlEnvironment{}, err
	}
	state, stateFound, err := LoadState(layout.StateFile)
	if err != nil {
		return controlEnvironment{}, err
	}
	if !stateFound || state.Phase != "complete" {
		return controlEnvironment{}, fmt.Errorf("bound environment %s is not completely initialized; run just dev-init first", binding.Name)
	}
	env.bound = true
	env.binding = binding
	env.layout = layout
	env.state = state
	env.configPath = layout.GeneratedConfig
	env.workerMode = detectWorkerMode(env.configPath)
	return env, nil
}

func verifyBoundControlRegistry(root string, binding EnvBinding) error {
	registry, err := OpenRegistry(root)
	if err != nil {
		return err
	}
	registered, found, err := registry.Get(binding.Name)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if registered.EnvID != binding.EnvID {
		return fmt.Errorf("environment %s belongs to another binding (%s)", binding.Name, registered.EnvID)
	}
	if registeredRoot, evalErr := filepathEvalSymlinks(registered.Worktree); evalErr == nil && registeredRoot != root {
		return fmt.Errorf("environment %s is bound to %s, not %s", binding.Name, registeredRoot, root)
	}
	return nil
}

type partialWorkerModeConfig struct {
	EnvironmentRunner struct {
		CloudHarness bool `yaml:"cloud_harness"`
	} `yaml:"environment_runner"`
}

func detectWorkerMode(configPath string) string {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return "brain"
	}
	var parsed partialWorkerModeConfig
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return "brain"
	}
	if parsed.EnvironmentRunner.CloudHarness {
		return "harness"
	}
	return "brain"
}

func CollectControlStatus(ctx context.Context, cwd, targetWorktree string) (ControlStatusReport, error) {
	env, err := resolveControlEnvironment(cwd, targetWorktree)
	if err != nil {
		return ControlStatusReport{}, err
	}
	return collectEnvironmentStatus(ctx, env)
}

func collectEnvironmentStatus(ctx context.Context, env controlEnvironment) (ControlStatusReport, error) {
	return collectEnvironmentStatusWithOptions(ctx, env, true)
}

func collectServiceStatus(ctx context.Context, env controlEnvironment) (ControlStatusReport, error) {
	return collectEnvironmentStatusWithOptions(ctx, env, false)
}

func collectEnvironmentStatusWithOptions(ctx context.Context, env controlEnvironment, includeSandboxes bool) (ControlStatusReport, error) {
	procs, err := scanWorktreeProcesses(ctx, env.root)
	if err != nil {
		return ControlStatusReport{}, err
	}
	panes := discoverHerdrPanes(ctx, env.root)
	report := ControlStatusReport{
		Worktree:   env.root,
		Enabled:    env.bound,
		WorkerMode: env.workerMode,
		Sandboxes:  []SandboxStatus{},
	}
	if env.bound {
		report.Name = env.binding.Name
		report.EnvID = env.binding.EnvID
		report.APIURL = "http://" + env.layout.APIRoute + ".localhost"
		if env.state.Runtime != nil {
			report.LBPort = env.state.Runtime.APIPort
			report.LBHealthy = caddyHealthy(ctx, report.LBPort) == nil
		}
		if includeSandboxes {
			sandboxes, sbxErr := inspectEnvironmentSandboxes(ctx, env)
			if sbxErr == nil {
				report.Sandboxes = sandboxes
			}
		}
	}
	report.Servers = assembleServerStatuses(ctx, env, procs, panes)
	report.Workers = assembleWorkerStatuses(ctx, env, procs, panes)
	report.ToolWorkers = assembleToolWorkerStatuses(ctx, env, procs, panes)
	return report, nil
}

func scanWorktreeProcesses(ctx context.Context, root string) ([]discoveredProcess, error) {
	for _, tool := range []string{"ps", "lsof"} {
		if _, err := exec.LookPath(tool); err != nil {
			return nil, err
		}
	}
	data, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,command=").Output()
	if err != nil {
		return nil, err
	}
	var found []discoveredProcess
	for _, line := range strings.Split(string(data), "\n") {
		proc, ok := parseProcessLine(root, line)
		if !ok {
			continue
		}
		cwd, cwdErr := localProcessCwd(ctx, proc.pid)
		if cwdErr != nil || !serviceDirectory(root, cwd) {
			continue
		}
		if proc.kind == "server" {
			proc.listenPort = firstListeningPort(ctx, proc.pid)
		}
		found = append(found, proc)
	}
	slices.SortFunc(found, func(a, b discoveredProcess) int {
		return a.pid - b.pid
	})
	return found, nil
}

func parseProcessLine(root, rawLine string) (discoveredProcess, bool) {
	trimmed := strings.TrimSpace(rawLine)
	fields := strings.Fields(trimmed)
	if len(fields) < 3 {
		return discoveredProcess{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid == os.Getpid() {
		return discoveredProcess{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return discoveredProcess{}, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))
	command := strings.TrimSpace(strings.TrimPrefix(rest, fields[1]))
	kind, instance, stateFile := classifyControlCommand(root, command)
	if kind == "" {
		return discoveredProcess{}, false
	}
	return discoveredProcess{
		pid:       pid,
		ppid:      ppid,
		command:   command,
		kind:      kind,
		instance:  instance,
		stateFile: stateFile,
	}, true
}

func classifyControlCommand(root, command string) (string, int, string) {
	workerBin := filepath.Join(root, "tmp", "dev-harness", "exe", "oma-harness-worker")
	if command == workerBin || strings.HasPrefix(command, workerBin+" ") {
		inst, stateFile := parseWorkerFlags(strings.Fields(command)[1:])
		return "harness-worker", inst, stateFile
	}
	toolWorkerBin := filepath.Join(root, "tmp", "dev-tool-worker", "exe", "oma-tool-worker")
	if command == toolWorkerBin || strings.HasPrefix(command, toolWorkerBin+" ") {
		inst, stateFile := parseWorkerFlags(strings.Fields(command)[1:])
		return "tool-worker", inst, stateFile
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return "", 0, ""
	}
	executable := filepath.Base(fields[0])
	if (executable == "open-managed-agents" || executable == "oma-server") && strings.Contains(fields[0], "/exe/") {
		return "server", 0, ""
	}
	args := fields[1:]
	joinedArgs := strings.Join(args, " ")
	switch executable {
	case "bash":
		if matchesScriptInvocation(joinedArgs, "./scripts/restart-harness.sh", filepath.Join(root, "scripts", "restart-harness.sh")) {
			if slices.Contains(args, "--recipe") {
				return "", 0, ""
			}
			return "harness-launcher", parseReplicaArg(args[1:]), ""
		}
		if matchesScriptInvocation(joinedArgs, "./scripts/restart-tool-worker.sh", filepath.Join(root, "scripts", "restart-tool-worker.sh")) {
			return "tool-launcher", parseReplicaArg(args[1:]), ""
		}
		if matchesScriptInvocation(joinedArgs, "./scripts/restart-server.sh", filepath.Join(root, "scripts", "restart-server.sh")) {
			return "server-launcher", parseReplicaArg(args[1:]), ""
		}
	case "go":
		if joinedArgs == "run ." || joinedArgs == "run ./cmd/oma-server" {
			return "server", 1, ""
		}
	case "bun", "node":
		for _, entry := range []string{"src/main.ts", "dist/main.js", "bin/oma-brain-dsh"} {
			if joinedArgs == entry || joinedArgs == "run "+entry || joinedArgs == filepath.Join(root, "oma-brain-dsh", entry) {
				return "brain-worker", 1, ""
			}
		}
	}
	return "", 0, ""
}

func parseWorkerFlags(args []string) (int, string) {
	var instance int
	var stateFile string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-instance", "--instance":
			if i+1 < len(args) {
				if parsed, err := strconv.Atoi(args[i+1]); err == nil && parsed > 0 {
					instance = parsed
				}
				i++
			}
		case "-state-file", "--state-file":
			if i+1 < len(args) {
				stateFile = args[i+1]
				i++
			}
		}
	}
	return instance, stateFile
}

func parseReplicaArg(args []string) int {
	for _, arg := range args {
		switch arg {
		case "1":
			return 1
		case "2":
			return 2
		case "3":
			return 3
		}
	}
	return 0
}

func firstListeningPort(ctx context.Context, pid int) int {
	data, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN", "-Fn").Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		idx := strings.LastIndex(line, ":")
		if idx < 0 {
			continue
		}
		if port, convErr := strconv.Atoi(strings.TrimSpace(line[idx+1:])); convErr == nil && port > 0 {
			return port
		}
	}
	return 0
}

func assembleServerStatuses(ctx context.Context, env controlEnvironment, procs []discoveredProcess, panes map[string]string) []ServerReplicaStatus {
	replicaCount := 1
	var configuredPorts []int
	if env.bound {
		replicaCount = ServerReplicaCount
		if env.state.Runtime != nil {
			configuredPorts = clonePorts(env.state.Runtime.APIServerPorts)
		}
	}
	statuses := make([]ServerReplicaStatus, replicaCount)
	for i := range replicaCount {
		idx := i + 1
		paneLabel := "oma-server"
		if env.bound {
			paneLabel = fmt.Sprintf("oma-server-%d", idx)
		}
		port := 0
		if i < len(configuredPorts) {
			port = configuredPorts[i]
		}
		statuses[i] = ServerReplicaStatus{
			Instance:  idx,
			Port:      port,
			HerdrPane: panes[paneLabel],
			State:     "stopped",
		}
	}
	assignServerProcesses(ctx, statuses, procs)
	return statuses
}

func assignServerProcesses(ctx context.Context, statuses []ServerReplicaStatus, procs []discoveredProcess) {
	launcherByPID := make(map[int]discoveredProcess)
	for _, proc := range procs {
		if proc.kind != "server-launcher" {
			continue
		}
		launcherByPID[proc.pid] = proc
		if proc.instance >= 1 && proc.instance <= len(statuses) {
			statuses[proc.instance-1].LauncherPID = proc.pid
		}
	}
	var unassigned []discoveredProcess
	for _, proc := range procs {
		if proc.kind != "server" {
			continue
		}
		matched := matchServerReplica(statuses, proc, launcherByPID)
		if !matched {
			unassigned = append(unassigned, proc)
		}
	}
	for _, proc := range unassigned {
		for i := range statuses {
			if statuses[i].PID == 0 {
				applyServerProcess(ctx, &statuses[i], proc, launcherByPID)
				break
			}
		}
	}
	for i := range statuses {
		if statuses[i].PID == 0 && statuses[i].LauncherPID > 0 {
			statuses[i].State = "starting"
		}
	}
}

func matchServerReplica(statuses []ServerReplicaStatus, proc discoveredProcess, launcherByPID map[int]discoveredProcess) bool {
	if proc.listenPort > 0 {
		for i := range statuses {
			if statuses[i].Port == proc.listenPort && statuses[i].PID == 0 {
				applyServerProcess(context.Background(), &statuses[i], proc, launcherByPID)
				return true
			}
		}
	}
	if launcher, ok := launcherByPID[proc.ppid]; ok && launcher.instance >= 1 && launcher.instance <= len(statuses) {
		target := &statuses[launcher.instance-1]
		if target.PID == 0 {
			applyServerProcess(context.Background(), target, proc, launcherByPID)
			return true
		}
	}
	return false
}

func applyServerProcess(ctx context.Context, status *ServerReplicaStatus, proc discoveredProcess, launcherByPID map[int]discoveredProcess) {
	status.PID = proc.pid
	if proc.listenPort > 0 {
		status.Port = proc.listenPort
	}
	if status.LauncherPID == 0 {
		if launcher, ok := launcherByPID[proc.ppid]; ok {
			status.LauncherPID = launcher.pid
		}
	}
	if status.Port > 0 && httpEndpointHealthy(ctx, status.Port, "/readyz", "server") == nil {
		status.State = "running"
		status.Ready = true
		return
	}
	if proc.listenPort > 0 {
		status.State = "unhealthy"
		return
	}
	status.State = "starting"
}

func assembleWorkerStatuses(ctx context.Context, env controlEnvironment, procs []discoveredProcess, panes map[string]string) []WorkerReplicaStatus {
	if env.workerMode == "brain" {
		return assembleBrainStatuses(procs, panes)
	}
	count := 1
	if env.bound {
		count = WorkerReplicaCount
	}
	statuses := make([]WorkerReplicaStatus, count)
	panePIDInstance := mapPaneWorkerPIDs(ctx, env.root, panes, count)
	for i := range count {
		idx := i + 1
		statuses[i] = WorkerReplicaStatus{
			Instance:  idx,
			Kind:      "harness",
			HerdrPane: panes[fmt.Sprintf("oma-harness-%d", idx)],
			State:     "stopped",
		}
	}
	assignManagedWorkerProcesses(ctx, env, statuses, procs, panePIDInstance, "harness-launcher", "harness-worker", "worker")
	return statuses
}

func assembleToolWorkerStatuses(ctx context.Context, env controlEnvironment, procs []discoveredProcess, panes map[string]string) []WorkerReplicaStatus {
	if env.workerMode != "harness" {
		return nil
	}
	statuses := make([]WorkerReplicaStatus, ToolWorkerReplicaCount)
	paneLabels := make([]string, ToolWorkerReplicaCount)
	for i := range ToolWorkerReplicaCount {
		idx := i + 1
		paneLabel := "oma-tool-worker"
		if panes[paneLabel] == "" {
			paneLabel = fmt.Sprintf("oma-tool-worker-%d", idx)
		}
		paneLabels[i] = paneLabel
		statuses[i] = WorkerReplicaStatus{
			Instance:  idx,
			Kind:      "tool",
			HerdrPane: panes[paneLabel],
			State:     "stopped",
		}
	}
	panePIDInstance := mapLabeledPanePIDs(ctx, env.root, panes, paneLabels)
	assignManagedWorkerProcesses(ctx, env, statuses, procs, panePIDInstance, "tool-launcher", "tool-worker", "tool-worker")
	return statuses
}

func mapLabeledPanePIDs(ctx context.Context, root string, panes map[string]string, labels []string) map[int]int {
	mapping := make(map[int]int)
	for i, label := range labels {
		paneID := panes[label]
		if paneID == "" {
			continue
		}
		info, ok := readHerdrProcessInfo(ctx, paneID)
		if !ok {
			continue
		}
		for _, fg := range info.Result.ProcessInfo.ForegroundProcesses {
			if fg.Cwd == root && fg.PID != info.Result.ProcessInfo.ShellPID {
				mapping[fg.PID] = i + 1
			}
		}
	}
	return mapping
}

func assembleBrainStatuses(procs []discoveredProcess, panes map[string]string) []WorkerReplicaStatus {
	status := WorkerReplicaStatus{
		Instance:  1,
		Kind:      "brain",
		HerdrPane: panes["oma-brain"],
		State:     "stopped",
	}
	for _, proc := range procs {
		if proc.kind == "brain-worker" {
			status.PID = proc.pid
			status.State = "running"
			status.Ready = true
			break
		}
	}
	return []WorkerReplicaStatus{status}
}

func mapPaneWorkerPIDs(ctx context.Context, root string, panes map[string]string, count int) map[int]int {
	labels := make([]string, count)
	for i := range count {
		labels[i] = fmt.Sprintf("oma-harness-%d", i+1)
	}
	return mapLabeledPanePIDs(ctx, root, panes, labels)
}

func assignManagedWorkerProcesses(
	ctx context.Context,
	env controlEnvironment,
	statuses []WorkerReplicaStatus,
	procs []discoveredProcess,
	panePIDInstance map[int]int,
	launcherKind string,
	workerKind string,
	statePrefix string,
) {
	launcherInstance := make(map[int]int)
	var unassignedLaunchers []discoveredProcess
	for _, proc := range procs {
		if proc.kind != launcherKind {
			continue
		}
		idx := proc.instance
		if idx == 0 {
			idx = panePIDInstance[proc.pid]
		}
		if idx >= 1 && idx <= len(statuses) && statuses[idx-1].LauncherPID == 0 {
			statuses[idx-1].LauncherPID = proc.pid
			launcherInstance[proc.pid] = idx
		} else {
			unassignedLaunchers = append(unassignedLaunchers, proc)
		}
	}
	for _, proc := range unassignedLaunchers {
		for i := range statuses {
			if statuses[i].LauncherPID == 0 {
				statuses[i].LauncherPID = proc.pid
				launcherInstance[proc.pid] = i + 1
				break
			}
		}
	}
	var unassignedWorkers []discoveredProcess
	for _, proc := range procs {
		if proc.kind != workerKind {
			continue
		}
		idx := proc.instance
		if idx == 0 {
			idx = panePIDInstance[proc.pid]
		}
		if idx == 0 {
			idx = launcherInstance[proc.ppid]
		}
		if idx >= 1 && idx <= len(statuses) && statuses[idx-1].PID == 0 {
			populateManagedWorker(ctx, env, &statuses[idx-1], proc, statePrefix)
		} else {
			unassignedWorkers = append(unassignedWorkers, proc)
		}
	}
	for _, proc := range unassignedWorkers {
		for i := range statuses {
			if statuses[i].PID == 0 {
				populateManagedWorker(ctx, env, &statuses[i], proc, statePrefix)
				break
			}
		}
	}
	for i := range statuses {
		if statuses[i].PID == 0 && statuses[i].LauncherPID > 0 {
			statuses[i].State = "restarting"
		}
	}
}

func populateManagedWorker(ctx context.Context, env controlEnvironment, status *WorkerReplicaStatus, proc discoveredProcess, statePrefix string) {
	status.PID = proc.pid
	statePath := proc.stateFile
	if statePath == "" && env.bound {
		statePath = filepath.Join(env.layout.StateDir, "ctl", fmt.Sprintf("%s-%d.json", statePrefix, status.Instance))
	}
	if runtimeState, ok := loadLiveWorkerStateFile(statePath, proc.pid); ok {
		status.WorkerID = runtimeState.WorkerID
		status.MCPWorkerUUID = runtimeState.MCPWorkerUUID
		status.Ready = runtimeState.Ready
		status.ActiveLoops = runtimeState.ActiveLoops
		status.ActiveMCPCalls = runtimeState.ActiveMCPCalls
		status.ActiveSessions = runtimeState.ActiveSessions
		status.RecentSessions = runtimeState.RecentSessions
		status.SessionTimestamps = runtimeState.SessionTimestamps
		status.HistoryCache = runtimeState.HistoryCache
		status.ActiveTurns = runtimeState.ActiveTurns
		if runtimeState.Ready {
			status.State = "running"
		} else {
			status.State = "starting"
		}
		return
	}
	if status.HerdrPane != "" {
		populateWorkerFromHerdrLogs(ctx, status)
		return
	}
	status.State = "running"
	status.Ready = true
}

func loadLiveWorkerStateFile(path string, expectedPID int) (harnessworker.RuntimeState, bool) {
	if path == "" {
		return harnessworker.RuntimeState{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return harnessworker.RuntimeState{}, false
	}
	var state harnessworker.RuntimeState
	if err := json.Unmarshal(raw, &state); err != nil || state.PID != expectedPID {
		return harnessworker.RuntimeState{}, false
	}
	return state, true
}

var (
	herdrLogPrefixRe = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}\.\d+ (?:INFO|WARN) (?:\[harness_worker\] )?(.+)$`)
	herdrLoopRe      = regexp.MustCompile(`^(harness (?:turn claimed|loop finished)) pid=(\d+) loop_id=(\d+) (.*)$`)
	herdrFieldRe     = regexp.MustCompile(`\b(session_id|turn_id|active_loops)=([^\s]+)`)
)

func populateWorkerFromHerdrLogs(ctx context.Context, status *WorkerReplicaStatus) {
	out, err := exec.CommandContext(ctx, "herdr", "pane", "read", status.HerdrPane, "--source", "recent-unwrapped", "--lines", "200", "--raw").Output()
	if err != nil {
		status.State = "running"
		status.Ready = true
		return
	}
	type claimPair struct {
		session string
		turn    string
	}
	loops := make(map[string]claimPair)
	ready := false
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimRight(rawLine, "\r\n")
		match := herdrLogPrefixRe.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		msg := match[1]
		if msg == "harness worker ready" || strings.HasPrefix(msg, "harness worker ready ") || msg == "tool worker ready" || strings.HasPrefix(msg, "tool worker ready ") {
			ready = true
			continue
		}
		loopMatch := herdrLoopRe.FindStringSubmatch(msg)
		if loopMatch == nil {
			continue
		}
		pidVal, convErr := strconv.Atoi(loopMatch[2])
		if convErr != nil || pidVal != status.PID {
			continue
		}
		ready = true
		event, loopID, fields := loopMatch[1], loopMatch[3], loopMatch[4]
		if event == "harness loop finished" {
			delete(loops, loopID)
			continue
		}
		pair := loops[loopID]
		for _, kv := range herdrFieldRe.FindAllStringSubmatch(fields, -1) {
			switch kv[1] {
			case "session_id":
				pair.session = kv[2]
			case "turn_id":
				pair.turn = kv[2]
			}
		}
		loops[loopID] = pair
	}
	var sessions, turns []string
	for _, pair := range loops {
		if pair.session != "" && !slices.Contains(sessions, pair.session) {
			sessions = append(sessions, pair.session)
		}
		if pair.turn != "" && !slices.Contains(turns, pair.turn) {
			turns = append(turns, pair.turn)
		}
	}
	slices.Sort(sessions)
	slices.Sort(turns)
	status.Ready = ready
	status.ActiveLoops = len(loops)
	status.ActiveSessions = sessions
	status.ActiveTurns = turns
	if ready {
		status.State = "running"
	} else {
		status.State = "starting"
	}
}

func discoverHerdrPanes(ctx context.Context, root string) map[string]string {
	panes := make(map[string]string)
	if _, err := exec.LookPath("herdr"); err != nil {
		return panes
	}
	wsOut, err := exec.CommandContext(ctx, "herdr", "workspace", "list").Output()
	if err != nil {
		return panes
	}
	var wsResp herdrWorkspaceListResponse
	if err := json.Unmarshal(wsOut, &wsResp); err != nil {
		return panes
	}
	for _, ws := range wsResp.Result.Workspaces {
		if ws.WorkspaceID == "" {
			continue
		}
		paneOut, paneErr := exec.CommandContext(ctx, "herdr", "pane", "list", "--workspace", ws.WorkspaceID).Output()
		if paneErr != nil {
			continue
		}
		var paneResp herdrPaneListResponse
		if err := json.Unmarshal(paneOut, &paneResp); err != nil {
			continue
		}
		for _, pane := range paneResp.Result.Panes {
			if !isManagedServicePaneLabel(pane.Label) {
				continue
			}
			cwd := pane.ForegroundCwd
			if cwd == "" {
				cwd = pane.Cwd
			}
			if cwd != "" && paneBelongsToWorktree(ctx, root, cwd) {
				panes[pane.Label] = pane.PaneID
			}
		}
	}
	return panes
}

func isManagedServicePaneLabel(label string) bool {
	switch label {
	case "oma-server", "oma-server-1", "oma-server-2", "oma-server-3",
		"oma-harness", "oma-harness-1", "oma-harness-2", "oma-harness-3",
		"oma-tool-worker", "oma-tool-worker-1", "oma-tool-worker-2", "oma-tool-worker-3",
		"oma-brain", "web", "harness-status":
		return true
	default:
		return false
	}
}

func paneBelongsToWorktree(ctx context.Context, root, cwd string) bool {
	if serviceDirectory(root, cwd) {
		return true
	}
	out, err := exec.CommandContext(ctx, "git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return false
		}
		return false
	}
	resolved, evalErr := filepathEvalSymlinks(strings.TrimSpace(string(out)))
	return evalErr == nil && resolved == root
}

func readHerdrProcessInfo(ctx context.Context, paneID string) (herdrProcessInfoResponse, bool) {
	out, err := exec.CommandContext(ctx, "herdr", "pane", "process-info", "--pane", paneID).Output()
	if err != nil {
		return herdrProcessInfoResponse{}, false
	}
	var resp herdrProcessInfoResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return herdrProcessInfoResponse{}, false
	}
	return resp, true
}
