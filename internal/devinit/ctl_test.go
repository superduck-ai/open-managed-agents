package devinit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

type ctlClusterFixture struct {
	root        string
	foreignRoot string
	binding     EnvBinding
	lbPort      int
	serverPorts []int
	e2bDeletes  *[]string
	dockerLog   string
}

func setupCtlFixture(t *testing.T) ctlClusterFixture {
	t.Helper()
	mainRoot, foreignRoot := recycleFixture(t)
	_, binding := bindRecycleFixture(t, mainRoot)
	bindRecycleFixture(t, foreignRoot)

	lbListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lbServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == caddyHealthPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})}
	go func() { _ = lbServer.Serve(lbListener) }()
	t.Cleanup(func() { _ = lbServer.Close() })
	lbPort := lbListener.Addr().(*net.TCPAddr).Port

	var mu sync.Mutex
	var deletedSandboxes []string
	e2bServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sandboxes/") {
			mu.Lock()
			deletedSandboxes = append(deletedSandboxes, strings.TrimPrefix(r.URL.Path, "/sandboxes/"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(e2bServer.Close)
	e2bAddr := e2bServer.Listener.Addr().(*net.TCPAddr)

	serverPorts, err := ProbeFreePorts(47100, 3, lbPort)
	if err != nil {
		t.Fatal(err)
	}
	writeCtlFixtureFiles(t, mainRoot, binding, lbPort, e2bAddr.Port, serverPorts)
	writeCtlFixtureFiles(t, foreignRoot, EnvBinding{Name: "foreign", EnvID: "foreign-id", Worktree: foreignRoot}, lbPort, e2bAddr.Port, []int{47901, 47902, 47903})

	dockerLog := installCtlFakeTools(t, binding.Name)
	buildCtlHelperBinaries(t, mainRoot)
	buildCtlHelperBinaries(t, foreignRoot)

	return ctlClusterFixture{
		root:        mainRoot,
		foreignRoot: foreignRoot,
		binding:     binding,
		lbPort:      lbPort,
		serverPorts: serverPorts,
		e2bDeletes:  &deletedSandboxes,
		dockerLog:   dockerLog,
	}
}

func writeCtlFixtureFiles(t *testing.T, root string, binding EnvBinding, lbPort, e2bPort int, serverPorts []int) {
	t.Helper()
	layout, err := NewLayout(binding, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".run"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "environment_runner:\n  cloud_harness: true\ne2b:\n  api_key: e2b_test_key\n"
	if err := os.WriteFile(baseConfigPath(root), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.GeneratedConfig, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	state := State{
		EnvID: binding.EnvID,
		Name:  binding.Name,
		Phase: phaseComplete,
		Runtime: &StackPorts{
			APIPort:        lbPort,
			APIServerPorts: serverPorts,
			E2BPort:        e2bPort,
		},
	}
	if err := SaveState(layout, state); err != nil {
		t.Fatal(err)
	}
}

func installCtlFakeTools(t *testing.T, envName string) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "docker.log")
	removedFlag := filepath.Join(binDir, "sbx_removed")
	dockerScript := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
cmd="$1"
shift
case "$cmd" in
  ps)
    if [ -f %q ]; then
      exit 0
    fi
    for arg in "$@"; do
      case "$arg" in
        *"name=^/e2b-envd-%s-"*)
          echo "9eb0c4118276abcdef"
          exit 0
          ;;
      esac
    done
    exit 0
    ;;
  inspect)
    echo '{"id":"9eb0c4118276abcdef","name":"/e2b-envd-%s-sbx_live_1","status":"running","labels":{"e2b.local.sandbox_id":"sbx_live_1","e2b.local.sandbox.metadata":"{\"environment_id\":\"env_1\",\"work_id\":\"work_1\",\"workspace_id\":\"ws_1\"}"}}'
    ;;
  rm)
    touch %q
    ;;
  kill|pause|unpause|compose)
    exit 0
    ;;
esac
`, logPath, removedFlag, envName, envName, removedFlag)
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(dockerScript), 0o700); err != nil {
		t.Fatal(err)
	}
	herdrStub := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "herdr"), []byte(herdrStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func buildCtlHelperBinaries(t *testing.T, root string) {
	t.Helper()
	srcDir := t.TempDir()
	serverSrc := filepath.Join(srcDir, "server.go")
	serverCode := `package main

import (
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	port := os.Getenv("TEST_SERVER_PORT")
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	_ = srv.Close()
}
`
	if err := os.WriteFile(serverSrc, []byte(serverCode), 0o600); err != nil {
		t.Fatal(err)
	}
	serverBin := filepath.Join(root, "tmp", "dev-server", "exe", "open-managed-agents")
	if err := os.MkdirAll(filepath.Dir(serverBin), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", serverBin, serverSrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake server: %s: %v", out, err)
	}

	workerSrc := filepath.Join(srcDir, "worker.go")
	workerCode := "package main\n\n" +
		"import (\n" +
		"\t\"encoding/json\"\n" +
		"\t\"flag\"\n" +
		"\t\"os\"\n" +
		"\t\"os/signal\"\n" +
		"\t\"path/filepath\"\n" +
		"\t\"strings\"\n" +
		"\t\"syscall\"\n" +
		"\t\"time\"\n" +
		")\n\n" +
		"type snapshot struct {\n" +
		"\tPID            int       `json:\"pid\"`\n" +
		"\tInstance       int       `json:\"instance\"`\n" +
		"\tReady          bool      `json:\"ready\"`\n" +
		"\tActiveLoops    int       `json:\"active_loops\"`\n" +
		"\tActiveSessions []string  `json:\"active_sessions,omitempty\"`\n" +
		"\tUpdatedAt      time.Time `json:\"updated_at\"`\n" +
		"}\n\n" +
		"func main() {\n" +
		"\t_ = flag.String(\"api-url\", \"\", \"\")\n" +
		"\t_ = flag.Bool(\"serve\", false, \"\")\n" +
		"\tinst := flag.Int(\"instance\", 0, \"\")\n" +
		"\tstateFile := flag.String(\"state-file\", \"\", \"\")\n" +
		"\tflag.Parse()\n" +
		"\tif *stateFile != \"\" {\n" +
		"\t\t_ = os.MkdirAll(filepath.Dir(*stateFile), 0o700)\n" +
		"\t\tvar sessions []string\n" +
		"\t\tif raw := os.Getenv(\"TEST_ACTIVE_SESSION\"); raw != \"\" {\n" +
		"\t\t\tsessions = strings.Split(raw, \",\")\n" +
		"\t\t}\n" +
		"\t\tpayload, _ := json.Marshal(snapshot{PID: os.Getpid(), Instance: *inst, Ready: true, ActiveLoops: len(sessions), ActiveSessions: sessions, UpdatedAt: time.Now().UTC()})\n" +
		"\t\t_ = os.WriteFile(*stateFile, payload, 0o600)\n" +
		"\t}\n" +
		"\tsig := make(chan os.Signal, 1)\n" +
		"\tsignal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)\n" +
		"\t<-sig\n" +
		"\tif *stateFile != \"\" {\n" +
		"\t\t_ = os.Remove(*stateFile)\n" +
		"\t}\n" +
		"}\n"
	if err := os.WriteFile(workerSrc, []byte(workerCode), 0o600); err != nil {
		t.Fatal(err)
	}
	workerBin := filepath.Join(root, "tmp", "dev-harness", "exe", "oma-harness-worker")
	if err := os.MkdirAll(filepath.Dir(workerBin), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", workerBin, workerSrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake worker: %s: %v", out, err)
	}

	scriptsDir := filepath.Join(root, "scripts")
	if err := os.MkdirAll(scriptsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	portsFile := filepath.Join(root, ".run", "generated", "state.json")
	restartServerScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
idx="${1:-1}"
port="$(bun -e 'const s = await Bun.file(%q).json(); console.log(s.runtime.api_server_ports[Number(process.argv[1]) - 1]);' "$idx")"
TEST_SERVER_PORT="$port" %q &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; exit 0' INT TERM
wait "$pid"
`, portsFile, serverBin)
	if err := os.WriteFile(filepath.Join(scriptsDir, "restart-server.sh"), []byte(restartServerScript), 0o700); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(root, ".run", "generated", "ctl")
	restartHarnessScript := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
idx="${1:-1}"
mkdir -p %q
while :; do
  %q -api-url http://localhost -serve -instance "$idx" -state-file "%s/worker-${idx}.json" &
  wpid=$!
  trap 'kill -TERM "$wpid" 2>/dev/null || true; wait "$wpid" 2>/dev/null || true; exit 0' INT TERM
  status=0
  wait "$wpid" || status=$?
  [[ "$status" -eq 0 ]] || sleep 0.2
done
`, stateDir, workerBin, stateDir)
	if err := os.WriteFile(filepath.Join(scriptsDir, "restart-harness.sh"), []byte(restartHarnessScript), 0o700); err != nil {
		t.Fatal(err)
	}
}

func startBackgroundTestCmd(t *testing.T, dir string, envVars []string, name string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), envVars...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd
}

func cleanupOwnedProcesses(t *testing.T, root string) {
	t.Helper()
	procs, err := scanWorktreeProcesses(context.Background(), root)
	if err != nil {
		return
	}
	for _, p := range procs {
		if handle, findErr := os.FindProcess(p.pid); findErr == nil {
			_ = handle.Kill()
		}
	}
}

func TestControlMultiReplicaLifecycleAndWorktreeIsolation(t *testing.T) {
	fx := setupCtlFixture(t)
	t.Cleanup(func() {
		cleanupOwnedProcesses(t, fx.root)
		cleanupOwnedProcesses(t, fx.foreignRoot)
	})

	foreignPort, err := ProbeFreePort(47850)
	if err != nil {
		t.Fatal(err)
	}
	foreignSrv := startBackgroundTestCmd(t, fx.foreignRoot, []string{"TEST_SERVER_PORT=" + strconv.Itoa(foreignPort)},
		filepath.Join(fx.foreignRoot, "tmp", "dev-server", "exe", "open-managed-agents"))
	foreignWrk := startBackgroundTestCmd(t, fx.foreignRoot, []string{"TEST_ACTIVE_SESSION=sesn_target"},
		filepath.Join(fx.foreignRoot, "tmp", "dev-harness", "exe", "oma-harness-worker"),
		"-api-url", "http://localhost", "-serve", "-instance", "1",
		"-state-file", filepath.Join(fx.foreignRoot, ".run", "generated", "ctl", "worker-1.json"))

	for idx := 1; idx <= 3; idx++ {
		startBackgroundTestCmd(t, fx.root, nil, "bash", "./scripts/restart-server.sh", strconv.Itoa(idx))
		sessionEnv := ""
		if idx == 2 {
			sessionEnv = "TEST_ACTIVE_SESSION=sesn_target"
		}
		startBackgroundTestCmd(t, fx.root, []string{sessionEnv}, "bash", "./scripts/restart-harness.sh", strconv.Itoa(idx))
	}

	awaitClusterReady(t, fx.root)

	status := runCtlJSON[ControlStatusReport](t, fx.root, ControlOptions{Resource: "status", Action: "status", JSON: true})
	if len(status.Servers) != 3 || len(status.Workers) != 3 || len(status.Sandboxes) != 1 {
		t.Fatalf("unexpected topology counts: servers=%d workers=%d sandboxes=%d", len(status.Servers), len(status.Workers), len(status.Sandboxes))
	}
	if !slices.Equal(status.Workers[1].ActiveSessions, []string{"sesn_target"}) {
		t.Fatalf("worker-2 active sessions = %v, want [sesn_target]", status.Workers[1].ActiveSessions)
	}
	origServer2PID := status.Servers[1].PID
	origWorker2PID := status.Workers[1].PID

	killSrv := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "server", Action: "kill", Instance: 2, JSON: true,
	})
	if len(killSrv.Targets) != 1 || killSrv.Targets[0].PreviousPID != origServer2PID || killSrv.Signal != "KILL" {
		t.Fatalf("unexpected server kill report: %+v", killSrv)
	}
	afterServerKill := runCtlJSON[ControlStatusReport](t, fx.root, ControlOptions{Resource: "status", Action: "status", JSON: true})
	if afterServerKill.Servers[0].State != "running" || afterServerKill.Servers[1].State != "stopped" || afterServerKill.Servers[2].State != "running" {
		t.Fatalf("unexpected server states after killing server-2: %+v", afterServerKill.Servers)
	}

	startSrv := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "server", Action: "start", Instance: 2, ReuseBuild: true, JSON: true, Timeout: 15 * time.Second,
	})
	if len(startSrv.Targets) != 1 || startSrv.Targets[0].CurrentPID <= 0 || startSrv.Targets[0].CurrentPID == origServer2PID {
		t.Fatalf("unexpected server start report: %+v", startSrv)
	}

	killWrk := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "worker", Action: "kill", SessionID: "sesn_target", JSON: true,
	})
	if len(killWrk.Targets) != 1 || killWrk.Targets[0].Instance != 2 || killWrk.Targets[0].PreviousPID != origWorker2PID {
		t.Fatalf("unexpected targeted worker kill report: %+v", killWrk)
	}
	time.Sleep(350 * time.Millisecond)
	afterWorkerKill := runCtlJSON[ControlStatusReport](t, fx.root, ControlOptions{Resource: "status", Action: "status", JSON: true})
	if afterWorkerKill.Workers[1].State != "stopped" || afterWorkerKill.Workers[0].State != "running" || afterWorkerKill.Workers[2].State != "running" {
		t.Fatalf("killed worker did not remain stopped or affected siblings: %+v", afterWorkerKill.Workers)
	}

	restartWrk := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "worker", Action: "start", Instance: 2, ReuseBuild: true, JSON: true, Timeout: 15 * time.Second,
	})
	if len(restartWrk.Targets) != 1 || restartWrk.Targets[0].CurrentPID <= 0 || restartWrk.Targets[0].CurrentPID == origWorker2PID {
		t.Fatalf("unexpected worker start report: %+v", restartWrk)
	}

	verifySandboxAndInfraActions(t, fx)

	if err := foreignSrv.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("foreign worktree server was harmed: %v", err)
	}
	if err := foreignWrk.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("foreign worktree worker was harmed: %v", err)
	}
}

func verifySandboxAndInfraActions(t *testing.T, fx ctlClusterFixture) {
	t.Helper()
	pauseRep := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "sandbox", Action: "pause", SandboxID: "sbx_live_1", JSON: true,
	})
	if len(pauseRep.Targets) != 1 || pauseRep.Targets[0].State != "paused" {
		t.Fatalf("unexpected sandbox pause report: %+v", pauseRep)
	}
	killContainerOnly := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "sandbox", Action: "kill", SandboxID: "sbx_live_1", ContainerOnly: true, JSON: true,
	})
	if killContainerOnly.Targets[0].State != "exited" || len(*fx.e2bDeletes) != 0 {
		t.Fatalf("container-only kill should not call E2B DELETE: %+v deletes=%v", killContainerOnly, *fx.e2bDeletes)
	}
	killFull := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "sandbox", Action: "kill", SandboxID: "sbx_live_1", JSON: true,
	})
	if killFull.Targets[0].State != "removed" || !slices.Equal(*fx.e2bDeletes, []string{"sbx_live_1"}) {
		t.Fatalf("full sandbox kill mismatch: %+v deletes=%v", killFull, *fx.e2bDeletes)
	}
	infraRep := runCtlJSON[ControlActionReport](t, fx.root, ControlOptions{
		Resource: "infra", Action: "restart", Service: "nats-2", JSON: true,
	})
	if len(infraRep.Targets) != 1 || infraRep.Targets[0].ID != "nats-2" {
		t.Fatalf("unexpected infra report: %+v", infraRep)
	}
	rawDockerLog, err := os.ReadFile(fx.dockerLog)
	if err != nil || !strings.Contains(string(rawDockerLog), "restart nats-2") {
		t.Fatalf("missing compose restart in docker log: %s (%v)", rawDockerLog, err)
	}
	var discard bytes.Buffer
	if err := RunControl(context.Background(), fx.root, ControlOptions{Resource: "infra", Action: "stop", Service: "unknown-svc"}, &discard); err == nil {
		t.Fatal("expected rejection of unknown infra service")
	}
}

func TestE2BSandboxMetadataLabelParsesHarnessSandboxUUID(t *testing.T) {
	var meta e2bSandboxMetadataLabel
	raw := `{"environment_id":"env_1","oma_sandbox_uuid":"sbx_uuid_123","workspace_id":"ws_1"}`
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatalf("unmarshal metadata label: %v", err)
	}
	if meta.EnvironmentID != "env_1" || meta.WorkspaceID != "ws_1" || meta.SandboxUUID != "sbx_uuid_123" || meta.WorkID != "" {
		t.Fatalf("unexpected parsed metadata: %+v", meta)
	}
}

func TestShouldInitServerCluster(t *testing.T) {
	root := t.TempDir()
	genDir := filepath.Join(root, ".run", "generated")
	if err := os.MkdirAll(genDir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := controlEnvironment{
		root: root,
		state: State{
			Runtime: &StackPorts{APIServerPorts: []int{40300, 40301, 40302}},
		},
	}
	if !shouldInitServerCluster(env, 3, ControlOptions{ReuseBuild: false}) {
		t.Fatal("expected true when ReuseBuild is false")
	}
	if !shouldInitServerCluster(controlEnvironment{root: root}, 3, ControlOptions{ReuseBuild: true}) {
		t.Fatal("expected true when runtime is nil")
	}
	if !shouldInitServerCluster(env, 3, ControlOptions{ReuseBuild: true}) {
		t.Fatal("expected true when config files are missing")
	}
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(genDir, fmt.Sprintf("config.server-%d.yaml", i)), []byte("server:\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if shouldInitServerCluster(env, 3, ControlOptions{ReuseBuild: true}) {
		t.Fatal("expected false when ReuseBuild is true and all server ports/configs exist")
	}
}

func awaitClusterReady(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		report, err := CollectControlStatus(context.Background(), root, "")
		if err == nil && len(report.Servers) == 3 && len(report.Workers) == 3 {
			allReady := report.LBHealthy
			for _, srv := range report.Servers {
				allReady = allReady && srv.Ready && srv.State == "running"
			}
			for _, wrk := range report.Workers {
				allReady = allReady && wrk.Ready && wrk.State == "running"
			}
			if allReady {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	var diag bytes.Buffer
	_ = RunControl(context.Background(), root, ControlOptions{Resource: "status", Action: "status"}, &diag)
	t.Fatalf("cluster fixture did not become ready:\n%s", diag.String())
}

func runCtlJSON[T any](t *testing.T, cwd string, opts ControlOptions) T {
	t.Helper()
	var out bytes.Buffer
	if err := RunControl(context.Background(), cwd, opts, &out); err != nil {
		t.Fatalf("RunControl(%+v) failed: %v", opts, err)
	}
	var decoded T
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode JSON %q: %v", out.String(), err)
	}
	return decoded
}

func TestLoadLiveWorkerStateFileRejectsMismatchedPID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker-1.json")
	state := harnessworker.RuntimeState{PID: 100, Instance: 1, Ready: true}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadLiveWorkerStateFile(path, 200); ok {
		t.Fatal("expected mismatched PID to be rejected")
	}
	if got, ok := loadLiveWorkerStateFile(path, 100); !ok || got.Instance != 1 {
		t.Fatalf("expected matching PID state, got %+v, %v", got, ok)
	}
}
