package environments

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	e2b "github.com/superduck-ai/e2b-go-sdk"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

func TestCanPoolSessionResources(t *testing.T) {
	if !canPoolSessionResources(nil) {
		t.Fatal("empty resources should be poolable")
	}
	if !canPoolSessionResources([]db.SessionResource{{ResourceType: sessionresource.FileType}}) {
		t.Fatal("file resources should be poolable")
	}
	if canPoolSessionResources([]db.SessionResource{
		{ResourceType: sessionresource.FileType},
		{ResourceType: sessionresource.GitRepositoryType},
	}) {
		t.Fatal("git repository resource must disable pooling to preserve local working tree")
	}
}

func TestNetworkPolicyHashCanonicalizesOrderAndDistinguishesPolicies(t *testing.T) {
	a := NetworkPolicyHash(e2bruntime.Resolution{
		AllowInternetAccess: false,
		Network:             &e2b.SandboxNetworkOpts{AllowOut: []string{"b.example.com", "a.example.com", "a.example.com"}},
	})
	b := NetworkPolicyHash(e2bruntime.Resolution{
		AllowInternetAccess: false,
		Network:             &e2b.SandboxNetworkOpts{AllowOut: []string{"a.example.com", "b.example.com"}},
	})
	c := NetworkPolicyHash(e2bruntime.Resolution{AllowInternetAccess: true})
	rawA, _ := json.Marshal(a)
	if len(rawA) == 0 || a != b {
		t.Fatalf("canonical hashes differ: %s vs %s", a, b)
	}
	if a == c {
		t.Fatalf("distinct network policies collided: %s", a)
	}
}

func TestSandboxSanitizeCommandEnforcesStrictIsolationAndFlush(t *testing.T) {
	cmd := sandboxSanitizeCommand()
	for _, want := range []string{
		"set -eu",
		"load_pid1_exe",
		"list_non_self_pids",
		"wait_pids_gone",
		"sleep 0.01",
		"wait_pids_gone \"$pids\" 100",
		"stop_pids_by_exe '*/environment-manager*' 1 0 || exit 11",
		"list_stray_pids",
		"readlink -f \"/proc/$pid/exe\"",
		"read_mountinfo",
		"sync -f \"$mp\"",
		"mountpoint -q",
		"fusermount -u",
		"umount \"$@\"",
		"umount \"$target\"",
		"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 1000 || exit 15",
		"verify_cleanup_roots_safe",
		"/mnt/memory /mnt/session /mnt/user-data /mnt/transcripts /run/ccr",
		"clean_dir /root/.claude/skills",
		"is_valid_sha256",
		"pool_compute_baseline_digest",
		"[ -f " + poolBaselineFilePath + " ] || exit 17",
		"/home/user /tmp /var/tmp /dev/shm",
		poolBaselineFilePath,
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("sanitize command missing %q: %s", want, cmd)
		}
	}
	for _, forbidden := range []string{
		"umount -l",
		"fusermount -uz",
		"fusermount3 -uz",
		"pkill -",
		"pgrep -f",
		"rm_rclone_pid",
		"baseline_pid=\"\"",
		"clean_bg_pid=\"\"",
		"[ -n \"$baseline_pid\" ]",
		"[ -n \"$clean_bg_pid\" ]",
	} {
		if strings.Contains(cmd, forbidden) {
			t.Fatalf("sanitize command must not contain %q: %s", forbidden, cmd)
		}
	}
	syncIdx := strings.Index(cmd, "sync_writable_mounts || exit 19")
	unmountVerifyIdx := strings.Index(cmd, "if has_rclone_mount; then")
	rcloneKillIdx := strings.Index(cmd, "stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 1000")
	verifySafeIdx := strings.Index(cmd, "\nverify_cleanup_roots_safe\n")
	cleanStartIdx := strings.Index(cmd, "\nclean_dir /root .claude\n")
	baselineStart := strings.Index(cmd, "[ -f "+poolBaselineFilePath+" ] || exit 17")
	if syncIdx < 0 || syncIdx >= unmountVerifyIdx || unmountVerifyIdx >= rcloneKillIdx || rcloneKillIdx >= verifySafeIdx || verifySafeIdx >= cleanStartIdx || cleanStartIdx >= baselineStart {
		t.Fatalf("sanitize order must be sync -> unmount -> rclone stop -> verify mounts/symlinks -> clean -> baseline: sync=%d unmount=%d rclone=%d safe=%d clean=%d baseline=%d",
			syncIdx, unmountVerifyIdx, rcloneKillIdx, verifySafeIdx, cleanStartIdx, baselineStart)
	}
	strayIfEnd := strings.Index(cmd, "fi\n[ -z \"$(list_stray_pids)\" ] || exit 12")
	if strayIfEnd < 0 || syncIdx <= strayIfEnd {
		t.Fatalf("stray PID check must be unconditional and precede unmount: strayIfEnd=%d syncIdx=%d", strayIfEnd, syncIdx)
	}
	funcs := poolBaselineFunctionsForRoot("")
	for _, want := range []string{
		"/usr/local/lib",
		"/usr/lib/node_modules",
		"/usr/lib/python3/dist-packages",
		"/usr/lib/python3/site-packages",
		"/usr/lib/python3.*/site-packages",
		poolReadonlyPythonPath,
		"/etc/environment",
		"/etc/hosts",
		"/etc/profile.d",
		"/etc/ld.so.preload",
		"/etc/ld.so.conf.d",
		"/var/spool/cron",
		"/etc/cron.d",
		"%p|%y|%i|%m|%s|%T@|%C@|%l",
		"readlink -f \"$_lnk\"",
	} {
		if !strings.Contains(funcs, want) {
			t.Fatalf("baseline digest functions missing %q: %s", want, funcs)
		}
	}
	for _, forbidden := range []string{"-maxdepth 1", "-maxdepth 2", "|| true"} {
		if strings.Contains(funcs, forbidden) {
			t.Fatalf("baseline digest functions must not contain %q: %s", forbidden, funcs)
		}
	}
	umountIdx := strings.Index(cmd, "umount \"$target\"")
	fm3Idx := strings.Index(cmd, "fusermount3 -u \"$target\"")
	if umountIdx < 0 || fm3Idx < 0 || umountIdx >= fm3Idx {
		t.Fatalf("unmount_once must prefer synchronous kernel umount before fusermount3 fallback: %s", cmd)
	}
	if !strings.Contains(cmd, poolReadonlyPythonPath) || !strings.Contains(cmd, "rm -rf /home/user/.local") {
		t.Fatalf("sanitize command must check readonly preinstalled python mount with full fallback: %s", cmd)
	}
	baselineCmd := writePoolBaselineCommand()
	if !strings.Contains(baselineCmd, "mount --bind "+poolReadonlyPythonPath) || !strings.Contains(baselineCmd, "mount -o remount,bind,ro "+poolReadonlyPythonPath) || !strings.Contains(baselineCmd, "is_valid_sha256 \"$digest\"") {
		t.Fatalf("baseline command must bind-remount preinstalled python readonly and validate digest: %s", baselineCmd)
	}
}

func TestPoolLimiterBacksOffAndCancelsQueuedRequests(t *testing.T) {
	var limiter poolLimiter
	key := db.SandboxPoolKey{EnvironmentUUID: "env"}
	var probes atomic.Int64
	started := make(chan struct{})
	probe := func() (db.SandboxPoolEntry, bool, error) {
		if probes.Add(1) == 1 {
			close(started)
		}
		return db.SandboxPoolEntry{}, false, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := limiter.acquire(ctx, key, probe); done <- err }()
	<-started
	queued, stop := context.WithTimeout(ctx, 450*time.Millisecond)
	defer stop()
	if _, err := limiter.acquire(queued, key, probe); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued acquire: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if n := probes.Load(); n > 3 || limiter.hasWaiters(key) {
		t.Fatalf("probes=%d leaked waiters=%t", n, limiter.hasWaiters(key))
	}
}

func TestPoolLimiterPreservesReturnDuringProbe(t *testing.T) {
	var limiter poolLimiter
	key := db.SandboxPoolKey{EnvironmentUUID: "env"}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	calls := 0
	entry, err := limiter.acquire(ctx, key, func() (db.SandboxPoolEntry, bool, error) {
		calls++
		if calls == 1 {
			limiter.notifyReturned(key)
			return db.SandboxPoolEntry{}, false, nil
		}
		return db.SandboxPoolEntry{UUID: "warm"}, true, nil
	})
	if err != nil || entry.UUID != "warm" || limiter.hasWaiters(key) {
		t.Fatalf("entry=%v err=%v", entry, err)
	}
}

func TestBuildSandboxPreparationStagesReappliesSourcesAndChecksManagerOnPoolReuse(t *testing.T) {
	runner := &Runner{managerArtifacts: &managerArtifactSource{}}
	reusedStages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{},
		"sbx-reused",
		false,
		true,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
	)
	var reusedNames []string
	for _, stage := range reusedStages {
		reusedNames = append(reusedNames, stage.name)
	}
	if strings.Join(reusedNames, ",") != "packages,manager_install,filestore" {
		t.Fatalf("reused stages = %v, want [packages manager_install filestore]", reusedNames)
	}
	coldStages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{},
		"sbx-cold",
		false,
		false,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
	)
	var coldNames []string
	for _, stage := range coldStages {
		coldNames = append(coldNames, stage.name)
	}
	if strings.Join(coldNames, ",") != "packages,manager_install,filestore" {
		t.Fatalf("cold stages = %v, want [packages manager_install filestore]", coldNames)
	}
}

func TestSandboxPoolKeyIncludesManagerVersionAndPreparesMetadata(t *testing.T) {
	work := db.EnvironmentWork{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1"}
	res := e2bruntime.Resolution{
		Template:            "base",
		AllowInternetAccess: true,
		Metadata:            map[string]string{"environment_id": "env_1"},
		Envs:                map[string]string{"ANTHROPIC_ENVIRONMENT_ID": "env_1", "ANTHROPIC_WORK_ID": "work_1"},
	}
	env := db.Environment{Config: []byte(`{"type":"cloud"}`)}
	kNone := sandboxPoolKeyForManager(work, env, res, "")
	kV1 := sandboxPoolKeyForManager(work, env, res, poolManagerIdentity(config.EnvironmentManagerArtifactConfig{URL: "https://cdn/em", Version: "1.0.0"}))
	kV2 := sandboxPoolKeyForManager(work, env, res, poolManagerIdentity(config.EnvironmentManagerArtifactConfig{URL: "https://cdn/em", Version: "1.1.0"}))
	if kV1.NetworkPolicyHash == kNone.NetworkPolicyHash || kV1.NetworkPolicyHash == kV2.NetworkPolicyHash {
		t.Fatalf("manager version changes must isolate pool keys: none=%s v1=%s v2=%s", kNone.NetworkPolicyHash, kV1.NetworkPolicyHash, kV2.NetworkPolicyHash)
	}

	prepared := preparePooledResolution(res, "sbx-uuid-1")
	if prepared.Metadata["oma_sandbox_uuid"] != "sbx-uuid-1" || prepared.Metadata["environment_id"] != "env_1" {
		t.Fatalf("prepared metadata = %+v", prepared.Metadata)
	}
	if _, exists := prepared.Envs["ANTHROPIC_WORK_ID"]; exists {
		t.Fatalf("prepared pooled envs retained ANTHROPIC_WORK_ID: %+v", prepared.Envs)
	}
	if _, exists := res.Metadata["oma_sandbox_uuid"]; exists {
		t.Fatal("preparePooledResolution mutated original metadata map")
	}
}

func notificationRunners(t *testing.T) (*Runner, *Runner) {
	t.Helper()
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatalf("nats server: %v", err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats did not become ready")
	}
	pubConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect pub: %v", err)
	}
	t.Cleanup(pubConn.Close)
	subConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect sub: %v", err)
	}
	t.Cleanup(subConn.Close)

	return &Runner{notifications: subConn}, &Runner{notifications: pubConn}
}

func TestPoolSanitizeLoadPID1ExeRepeatedCallSucceedsUnderSetE(t *testing.T) {
	lines := strings.Split(sandboxSanitizeCommand(), "\n")
	if len(lines) < 8 {
		t.Fatalf("unexpected pool_sanitize.sh length: %d", len(lines))
	}
	snippet := strings.Join(lines[:8], "\n") + "\nload_pid1_exe\nload_pid1_exe\n"
	cmd := exec.Command("sh", "-c", snippet)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("repeated load_pid1_exe failed under set -eu: %v\n%s", err, string(out))
	}
}

func TestPoolReturnWakesMatchingRemoteWaiter(t *testing.T) {
	waiter, owner := notificationRunners(t)
	waiter.cfg.SandboxLifecycle.PoolEnabled = true
	stop := waiter.subscribePoolReturns(t.Context())
	defer stop()
	if err := waiter.notifications.Flush(); err != nil {
		t.Fatal(err)
	}
	key := db.SandboxPoolKey{EnvironmentUUID: "env", Template: "test", NetworkPolicyHash: "one"}
	matching, leave := waiter.pool.join(key)
	defer leave()
	other, leaveOther := waiter.pool.join(db.SandboxPoolKey{EnvironmentUUID: "env", Template: "test", NetworkPolicyHash: "two"})
	defer leaveOther()
	owner.notifyPoolReturned(key)
	select {
	case <-matching.wake:
	case <-time.After(2 * time.Second):
		t.Fatal("no remote pool notification")
	}
	select {
	case <-other.wake:
		t.Fatal("notified a different pool")
	default:
	}
}

func TestNotifySandboxToolCallReadyCrossPodNATS(t *testing.T) {
	podA, podB := notificationRunners(t)
	readySub := podA.beginSandboxToolCallReadyWait(t.Context(), "sbx-cross-pod-1")
	defer readySub.close()

	if !podB.NotifySandboxToolCallReady("sbx-cross-pod-1") {
		t.Fatal("expected NATS ready publish to return true")
	}
	select {
	case <-readySub.readyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected cross-pod NATS wakeup for sandbox ready")
	}
}

func TestSandboxSanitizeUnmountsMemoryAndSkillsAfterFUSE(t *testing.T) {
	cmd := sandboxSanitizeCommand()
	stopRclone := strings.Index(cmd, "stop_pids_by_exe '/opt/rclone/rclone-filestore*'")
	unmountMemory := strings.Index(cmd, "unmount_strict /mnt/memory")
	cleanSkills := strings.Index(cmd, "clean_dir /root/.claude/skills")
	if stopRclone < 0 || unmountMemory < 0 || cleanSkills < 0 {
		t.Fatalf("missing sanitize stages: stopRclone=%d unmountMemory=%d cleanSkills=%d", stopRclone, unmountMemory, cleanSkills)
	}
	if unmountMemory <= stopRclone || cleanSkills <= unmountMemory {
		t.Fatalf("sanitize stage order wrong: stopRclone=%d unmountMemory=%d cleanSkills=%d", stopRclone, unmountMemory, cleanSkills)
	}
	for _, want := range []string{"clean_dir /root .claude", "clean_dir /root/.claude skills", "clean_dir /workspace", "/mnt/memory /mnt/session"} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("sanitize command missing %q", want)
		}
	}
}

func TestSandboxPoolKeyIncludesPackagesConfigHash(t *testing.T) {
	work := db.EnvironmentWork{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1"}
	res := e2bruntime.Resolution{Template: "base", AllowInternetAccess: true}
	baseEnv := db.Environment{Config: []byte(`{"type":"cloud"}`)}
	pkgEnvA := db.Environment{Config: []byte(`{"type":"cloud","packages":{"pip":["numpy==1.26.0"]}}`)}
	pkgEnvB := db.Environment{Config: []byte(`{"type":"cloud","packages":{"pip":["numpy==2.0.0"]}}`)}
	kBase := sandboxPoolKeyFor(work, baseEnv, res)
	kA := sandboxPoolKeyFor(work, pkgEnvA, res)
	kB := sandboxPoolKeyFor(work, pkgEnvB, res)
	if kBase.NetworkPolicyHash != NetworkPolicyHash(res) {
		t.Fatalf("base env hash drifted: %q", kBase.NetworkPolicyHash)
	}
	if kA.NetworkPolicyHash == kBase.NetworkPolicyHash || kA.NetworkPolicyHash == kB.NetworkPolicyHash {
		t.Fatalf("package config changes must isolate pool keys: base=%s a=%s b=%s", kBase.NetworkPolicyHash, kA.NetworkPolicyHash, kB.NetworkPolicyHash)
	}
}

type pauseSpyProvider struct {
	rcloneTestProvider
	pauseCalls atomic.Int32
	pauseErr   error
}

func (p *pauseSpyProvider) Pause(context.Context, string) error {
	p.pauseCalls.Add(1)
	return p.pauseErr
}

func TestPauseProviderWithRetryReturnsErrSandboxNotFound(t *testing.T) {
	provider := &pauseSpyProvider{pauseErr: sandboxruntime.ErrSandboxNotFound}
	runner := &Runner{provider: provider}
	confirmed, err := runner.pauseProviderWithRetry(t.Context(), db.EnvironmentSandbox{}, "prov-missing")
	if confirmed || !errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
		t.Fatalf("pauseProviderWithRetry = (%t, %v), want (false, ErrSandboxNotFound)", confirmed, err)
	}
	if calls := provider.pauseCalls.Load(); calls != 1 {
		t.Fatalf("Pause called %d times on ErrSandboxNotFound, want 1", calls)
	}
}

func TestSandboxPoolKeyIncludesNormalizedEnvironmentVariables(t *testing.T) {
	work := db.EnvironmentWork{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", EnvironmentUUID: "env-1"}
	res := e2bruntime.Resolution{Template: "base", AllowInternetAccess: true}
	nilEnv := db.Environment{Config: []byte(`{"type":"cloud"}`)}
	emptyEnv := db.Environment{Config: []byte(`{"type":"cloud","environment":{}}`)}
	nullEnv := db.Environment{Config: []byte(`{"type":"cloud","environment":null}`)}
	envAB := db.Environment{Config: []byte(`{"type":"cloud","environment":{"A":"1","B":"2"}}`)}
	envBA := db.Environment{Config: []byte(`{"type":"cloud","environment":{"B":"2","A":"1"}}`)}
	envChanged := db.Environment{Config: []byte(`{"type":"cloud","environment":{"A":"1","B":"3"}}`)}
	envAdded := db.Environment{Config: []byte(`{"type":"cloud","environment":{"A":"1","B":"2","C":"3"}}`)}
	envDeleted := db.Environment{Config: []byte(`{"type":"cloud","environment":{"A":"1"}}`)}

	kNil := sandboxPoolKeyFor(work, nilEnv, res)
	kEmpty := sandboxPoolKeyFor(work, emptyEnv, res)
	kNull := sandboxPoolKeyFor(work, nullEnv, res)
	if kNil.NetworkPolicyHash != kEmpty.NetworkPolicyHash || kNil.NetworkPolicyHash != kNull.NetworkPolicyHash {
		t.Fatalf("empty/nil environment maps must hash identically: nil=%s empty=%s null=%s", kNil.NetworkPolicyHash, kEmpty.NetworkPolicyHash, kNull.NetworkPolicyHash)
	}
	kAB := sandboxPoolKeyFor(work, envAB, res)
	kBA := sandboxPoolKeyFor(work, envBA, res)
	if kAB.NetworkPolicyHash != kBA.NetworkPolicyHash {
		t.Fatalf("reordered environment keys must hash identically: ab=%s ba=%s", kAB.NetworkPolicyHash, kBA.NetworkPolicyHash)
	}
	for name, other := range map[string]db.SandboxPoolKey{
		"nil":     kNil,
		"changed": sandboxPoolKeyFor(work, envChanged, res),
		"added":   sandboxPoolKeyFor(work, envAdded, res),
		"deleted": sandboxPoolKeyFor(work, envDeleted, res),
	} {
		if other.NetworkPolicyHash == kAB.NetworkPolicyHash {
			t.Fatalf("environment mutation %s produced identical pool key hash %s", name, other.NetworkPolicyHash)
		}
	}
}

func TestStripPooledResolutionEnvsOmitsWorkID(t *testing.T) {
	orig := e2bruntime.Resolution{
		Template: "tpl-1",
		Envs: map[string]string{
			"ANTHROPIC_ENVIRONMENT_ID": "env_1",
			"ANTHROPIC_WORK_ID":        "work_secret_1",
			"CUSTOM_VAR":               "keep_me",
		},
	}
	stripped := stripPooledResolutionEnvs(orig)
	if _, exists := stripped.Envs["ANTHROPIC_WORK_ID"]; exists {
		t.Fatalf("pooled resolution must omit ANTHROPIC_WORK_ID: %+v", stripped.Envs)
	}
	if stripped.Envs["ANTHROPIC_ENVIRONMENT_ID"] != "env_1" || stripped.Envs["CUSTOM_VAR"] != "keep_me" {
		t.Fatalf("pooled resolution lost non-work env vars: %+v", stripped.Envs)
	}
	if orig.Envs["ANTHROPIC_WORK_ID"] != "work_secret_1" {
		t.Fatalf("stripPooledResolutionEnvs mutated original map: %+v", orig.Envs)
	}
}

func TestSandboxSanitizeShellExecutionBehaviors(t *testing.T) {
	sanitizeScript := sandboxSanitizeCommand()

	t.Run("missing baseline file fails closed with exit 17", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "missing-baseline.sha256")
		checkLine := "[ -f " + poolBaselineFilePath + " ] || exit 17"
		if !strings.Contains(sanitizeScript, checkLine) {
			t.Fatalf("sanitize script missing fail-closed baseline check")
		}
		script := "set -eu\n" + strings.ReplaceAll(checkLine, poolBaselineFilePath, missingPath) + "\n"
		err := exec.Command("/bin/sh", "-c", script).Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
			t.Fatalf("expected exit code 17 when baseline file is missing, got err=%v", err)
		}
	})

	t.Run("wait_pids_gone waits for exit and stop_pids_by_exe fails closed without SIGKILL when force=0", func(t *testing.T) {
		waitStart := strings.Index(sanitizeScript, "wait_pids_gone() {")
		waitEnd := strings.Index(sanitizeScript[waitStart:], "  return 1\n}")
		stopStart := strings.Index(sanitizeScript, "stop_pids_by_exe() {")
		stopEnd := strings.Index(sanitizeScript[stopStart:], "  return 1\n}")
		if waitStart < 0 || waitEnd < 0 || stopStart < 0 || stopEnd < 0 {
			t.Fatalf("failed to extract helpers from sanitize script")
		}
		waitDef := sanitizeScript[waitStart : waitStart+waitEnd+len("  return 1\n}")]
		stopDef := sanitizeScript[stopStart : stopStart+stopEnd+len("  return 1\n}")]

		fakeProc := t.TempDir()
		pidDir := filepath.Join(fakeProc, "4242")
		if err := os.Mkdir(pidDir, 0o700); err != nil {
			t.Fatal(err)
		}
		patchedWait := strings.ReplaceAll(waitDef, `"/proc/$p"`, `"`+fakeProc+`/$p"`)
		killLog := filepath.Join(t.TempDir(), "signals.log")

		failClosedScript := "set -eu\n" +
			"kill() { printf '%s\\n' \"$*\" >> " + shellQuote(killLog) + "; }\n" +
			"cached_rclone_pids=4242\n" +
			patchedWait + "\n" +
			stopDef + "\n" +
			"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 1 || exit 15\n"
		err := exec.Command("/bin/sh", "-c", failClosedScript).Run()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 15 {
			t.Fatalf("expected fail-closed exit 15 without SIGKILL, got err=%v", err)
		}
		logged, readErr := os.ReadFile(killLog)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(logged), "-KILL") {
			t.Fatalf("force=0 must not send SIGKILL to rclone, signals=%q", string(logged))
		}
		if !strings.Contains(string(logged), "-TERM 4242") {
			t.Fatalf("expected SIGTERM to rclone, signals=%q", string(logged))
		}

		graceScript := "set -eu\n" + patchedWait + "\n(sleep 0.08; rmdir " + shellQuote(pidDir) + ") &\nwait_pids_gone 4242 200\n"
		started := time.Now()
		if out, err := exec.Command("/bin/sh", "-c", graceScript).CombinedOutput(); err != nil {
			t.Fatalf("wait_pids_gone with tries=200 failed: err=%v out=%q", err, string(out))
		}
		if elapsed := time.Since(started); elapsed < 50*time.Millisecond {
			t.Fatalf("wait_pids_gone with tries=200 returned too fast (%s)", elapsed)
		}
	})
}

func TestPoolBaselineAndFullSanitizeScriptEndToEnd(t *testing.T) {
	type sanitizeFixture struct {
		root          string
		procDir       string
		mountinfoFile string
		baselineFile  string
		shimDir       string
		linkPath      string
		linkTarget    string
		unmountLog    string
	}

	newFixture := func(t *testing.T) sanitizeFixture {
		t.Helper()
		base := t.TempDir()
		root := filepath.Join(base, "rootfs")
		procDir := filepath.Join(base, "proc")
		shimDir := filepath.Join(base, "bin")
		mountinfoFile := filepath.Join(base, "mountinfo")
		unmountLog := filepath.Join(base, "unmount.log")
		if err := os.MkdirAll(procDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(shimDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{
			"root/.claude/skills",
			"tmp",
			"var/tmp",
			"dev/shm",
			"workspace",
			"home/user/.local/share/oma/python/lib/python3.11/site-packages/oma_pkg",
			"mnt/session/outputs",
			"mnt/memory",
			"run/ccr",
			"etc/profile.d",
			"etc/ld.so.conf.d",
			"etc/cron.d",
			"var/spool/cron",
			"opt/linked_target",
		} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		files := map[string]string{
			"var/lib/dpkg/status": "Package: base\nStatus: install ok installed\n",
			"usr/local/lib/python3.11/site-packages/demo_pkg/sub/module.py":                  "VALUE = 1\n",
			"usr/lib/python3.12/site-packages/sys_pkg/nested/hook.py":                        "HOOK = True\n",
			"usr/lib/node_modules/@scope/pkg/node_modules/deep/index.js":                     "module.exports = 1;\n",
			"usr/local/lib/node_modules/cli/dist/main.js":                                    "console.log('ok');\n",
			"home/user/.local/share/oma/python/lib/python3.11/site-packages/oma_pkg/core.py": "CORE = 1\n",
			"opt/linked_target/real_mod.py":                                                  "TARGET = 1\n",
			"etc/environment":                                                                "PATH=/usr/local/bin:/usr/bin\n",
			"etc/hosts":                                                                      "127.0.0.1 localhost\n",
			"etc/profile.d/zz-oma-package-sources.sh":                                        "export PIP_INDEX_URL=https://pypi.example\n",
			"workspace/session.txt":                                                          "tenant data\n",
			"tmp/scratch.txt":                                                                "temp data\n",
			"root/.npmrc":                                                                    "registry=https://npm.example\n",
			"root/.claude/skills/skill.md":                                                   "skill\n",
			"home/user/.local/user-pkg.txt":                                                  "user pkg\n",
		}
		for rel, content := range files {
			full := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		linkTarget := filepath.Join(root, "opt/linked_target/real_mod.py")
		linkPath := filepath.Join(root, "usr/local/lib/python3.11/site-packages/demo_pkg/sub/current.py")
		if err := os.Symlink(linkTarget, linkPath); err != nil {
			t.Fatal(err)
		}

		baselineFile := filepath.Join(root, "run", "oma-pool-baseline.sha256")
		recordCmd := writePoolBaselineCommandForRoot(root, baselineFile)
		if out, err := exec.Command("/bin/sh", "-c", recordCmd).CombinedOutput(); err != nil {
			t.Fatalf("record baseline failed: %v\n%s", err, string(out))
		}

		rcloneMount := filepath.Join(root, "mnt/session/outputs")
		roPython := filepath.Join(root, strings.TrimPrefix(poolReadonlyPythonPath, "/"))
		devShm := filepath.Join(root, "dev/shm")
		initialMountinfo := strings.Join([]string{
			"10 1 0:10 / " + devShm + " rw,nosuid - tmpfs tmpfs rw",
			"11 1 0:11 / " + roPython + " ro,relatime - ext4 /dev/vda ro",
			"12 1 0:12 / " + rcloneMount + " rw,nosuid - fuse.rclone rclone rw",
		}, "\n") + "\n"
		if err := os.WriteFile(mountinfoFile, []byte(initialMountinfo), 0o644); err != nil {
			t.Fatal(err)
		}

		writeShim := func(name, body string) {
			if err := os.WriteFile(filepath.Join(shimDir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeShim("sync", "exit 0\n")
		writeShim("mountpoint", "exit 1\n")
		writeShim("umount", `
set -eu
[ -f `+shellQuote(filepath.Join(root, "workspace/session.txt"))+` ] || { echo "workspace deleted before umount" >&2; exit 99; }
printf '%s\n' "$*" >> `+shellQuote(unmountLog)+`
for target in "$@"; do
  grep -v " $target " `+shellQuote(mountinfoFile)+` > `+shellQuote(mountinfoFile+".next")+` || true
  mv -f `+shellQuote(mountinfoFile+".next")+` `+shellQuote(mountinfoFile)+`
done
exit 0
`)

		return sanitizeFixture{
			root: root, procDir: procDir, mountinfoFile: mountinfoFile,
			baselineFile: baselineFile, shimDir: shimDir,
			linkPath: linkPath, linkTarget: linkTarget, unmountLog: unmountLog,
		}
	}

	runSanitize := func(f sanitizeFixture) ([]byte, error) {
		script := buildPoolSanitizeCommand(f.root, f.procDir, f.mountinfoFile, f.baselineFile)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+f.shimDir+":"+os.Getenv("PATH"))
		return cmd.CombinedOutput()
	}

	t.Run("full script unmounts before deleting, cleans session dirs, preserves ro python, and passes", func(t *testing.T) {
		f := newFixture(t)
		out, err := runSanitize(f)
		if err != nil {
			t.Fatalf("clean sanitize failed: %v\n%s", err, string(out))
		}
		if _, err := os.Stat(f.unmountLog); err != nil {
			t.Fatalf("expected umount shim to run before cleanup: %v", err)
		}
		for _, gone := range []string{
			"workspace/session.txt",
			"tmp/scratch.txt",
			"root/.npmrc",
			"root/.claude/skills/skill.md",
			"home/user/.local/user-pkg.txt",
		} {
			if _, err := os.Stat(filepath.Join(f.root, gone)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be deleted, stat err=%v", gone, err)
			}
		}
		if _, err := os.Stat(filepath.Join(f.root, "home/user/.local/share/oma/python/lib/python3.11/site-packages/oma_pkg/core.py")); err != nil {
			t.Fatalf("ro python tree should be preserved: %v", err)
		}
	})

	t.Run("symlinked cleanup root exits 20 without deleting target", func(t *testing.T) {
		f := newFixture(t)
		outside := t.TempDir()
		precious := filepath.Join(outside, "precious.txt")
		if err := os.WriteFile(precious, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(f.root, "workspace")
		if err := os.RemoveAll(ws); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, ws); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.mountinfoFile, []byte("11 1 0:11 / "+filepath.Join(f.root, strings.TrimPrefix(poolReadonlyPythonPath, "/"))+" ro,relatime - ext4 /dev/vda ro\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 20 {
			t.Fatalf("symlinked root err = %v, want exit 20", err)
		}
		if _, err := os.Stat(precious); err != nil {
			t.Fatalf("symlinked cleanup root deleted outside target: %v", err)
		}
	})

	t.Run("unexpected active mount beneath cleanup root exits 19 without deleting files", func(t *testing.T) {
		f := newFixture(t)
		subDir := filepath.Join(f.root, "workspace/mounted")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		precious := filepath.Join(subDir, "durable.txt")
		if err := os.WriteFile(precious, []byte("do not delete"), 0o644); err != nil {
			t.Fatal(err)
		}
		mi, err := os.ReadFile(f.mountinfoFile)
		if err != nil {
			t.Fatal(err)
		}
		mi = append(mi, []byte("15 1 0:15 / "+subDir+" rw,relatime - ext4 /dev/vdb rw\n")...)
		if err := os.WriteFile(f.mountinfoFile, mi, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 19 {
			t.Fatalf("active mount under cleanup root err = %v, want exit 19", err)
		}
		if _, err := os.Stat(precious); err != nil {
			t.Fatalf("active mount file was deleted: %v", err)
		}
	})

	t.Run("unreadable mountinfo exits 19 without deleting files", func(t *testing.T) {
		f := newFixture(t)
		if err := os.Remove(f.mountinfoFile); err != nil {
			t.Fatal(err)
		}
		_, err := runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 19 {
			t.Fatalf("missing mountinfo err = %v, want exit 19", err)
		}
		if _, err := os.Stat(filepath.Join(f.root, "workspace/session.txt")); err != nil {
			t.Fatalf("workspace deleted despite missing mountinfo: %v", err)
		}
	})

	t.Run("empty mountinfo exits 19 without deleting files", func(t *testing.T) {
		f := newFixture(t)
		if err := os.RemoveAll(filepath.Join(f.root, strings.TrimPrefix(poolReadonlyPythonPath, "/"))); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.mountinfoFile, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 19 {
			t.Fatalf("empty mountinfo err = %v, want exit 19", err)
		}
		if _, err := os.Stat(filepath.Join(f.root, "workspace/session.txt")); err != nil {
			t.Fatalf("workspace deleted despite empty mountinfo: %v", err)
		}
	})

	t.Run("truncated mountinfo line ending at - ext4 exits 19 without deleting files", func(t *testing.T) {
		f := newFixture(t)
		if err := os.RemoveAll(filepath.Join(f.root, strings.TrimPrefix(poolReadonlyPythonPath, "/"))); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.mountinfoFile, []byte("11 1 0:11 / / rw,relatime - ext4\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 19 {
			t.Fatalf("truncated mountinfo err = %v, want exit 19", err)
		}
		if _, err := os.Stat(filepath.Join(f.root, "workspace/session.txt")); err != nil {
			t.Fatalf("workspace deleted despite truncated mountinfo: %v", err)
		}
	})

	t.Run("writable required ro python mount exits 17", func(t *testing.T) {
		f := newFixture(t)
		roPython := filepath.Join(f.root, strings.TrimPrefix(poolReadonlyPythonPath, "/"))
		if err := os.WriteFile(f.mountinfoFile, []byte("11 1 0:11 / "+roPython+" rw,relatime - ext4 /dev/vda rw\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
			t.Fatalf("writable ro python mount err = %v, want exit 17", err)
		}
	})

	t.Run("failing find traversal during baseline scan fails closed regardless of user privileges", func(t *testing.T) {
		f := newFixture(t)
		realFind, err := exec.LookPath("find")
		if err != nil {
			t.Fatal(err)
		}
		failingFind := "#!/bin/sh\nfor arg in \"$@\"; do case \"$arg\" in */usr/local/lib*) echo 'find: permission denied' >&2; exit 1 ;; esac; done\nexec " + shellQuote(realFind) + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(f.shimDir, "find"), []byte(failingFind), 0o755); err != nil {
			t.Fatal(err)
		}
		captureCmd := exec.Command("/bin/sh", "-c", writePoolBaselineCommandForRoot(f.root, f.baselineFile+".fail"))
		captureCmd.Env = append(os.Environ(), "PATH="+f.shimDir+":"+os.Getenv("PATH"))
		if err := captureCmd.Run(); err == nil {
			t.Fatal("baseline capture with failing find traversal must fail closed")
		}
		_, err = runSanitize(f)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
			t.Fatalf("sanitize with failing find traversal err = %v, want exit 17", err)
		}
	})

	mutations := []struct {
		name   string
		mutate func(t *testing.T, f sanitizeFixture)
	}{
		{
			name: "add nested file in python site-packages",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/local/lib/python3.11/site-packages/demo_pkg/sub/poison.py")
				if err := os.WriteFile(target, []byte("import os\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify nested file in python site-packages",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/local/lib/python3.11/site-packages/demo_pkg/sub/module.py")
				if err := os.WriteFile(target, []byte("VALUE = 2\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "delete nested file in system python site-packages",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/lib/python3.12/site-packages/sys_pkg/nested/hook.py")
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "add nested file in deep node_modules",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/lib/node_modules/@scope/pkg/node_modules/deep/backdoor.js")
				if err := os.WriteFile(target, []byte("require('child_process');\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify nested file in deep node_modules",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/lib/node_modules/@scope/pkg/node_modules/deep/index.js")
				if err := os.WriteFile(target, []byte("module.exports = 999;\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "delete nested file in local node_modules",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "usr/local/lib/node_modules/cli/dist/main.js")
				if err := os.Remove(target); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify target file of unchanged symlink in site-packages",
			mutate: func(t *testing.T, f sanitizeFixture) {
				if err := os.WriteFile(f.linkTarget, []byte("TARGET = 999\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "broken symlink in site-packages",
			mutate: func(t *testing.T, f sanitizeFixture) {
				if err := os.Remove(f.linkPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/nonexistent/target.py", f.linkPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify /etc/environment",
			mutate: func(t *testing.T, f sanitizeFixture) {
				if err := os.WriteFile(filepath.Join(f.root, "etc/environment"), []byte("EVIL=1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "add /etc/ld.so.preload",
			mutate: func(t *testing.T, f sanitizeFixture) {
				if err := os.WriteFile(filepath.Join(f.root, "etc/ld.so.preload"), []byte("/tmp/evil.so\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "add cron job in /etc/cron.d",
			mutate: func(t *testing.T, f sanitizeFixture) {
				if err := os.WriteFile(filepath.Join(f.root, "etc/cron.d/backdoor"), []byte("* * * * * root id\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "modify nested file in oma preinstalled python",
			mutate: func(t *testing.T, f sanitizeFixture) {
				target := filepath.Join(f.root, "home/user/.local/share/oma/python/lib/python3.11/site-packages/oma_pkg/core.py")
				if err := os.WriteFile(target, []byte("CORE = 2\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.mutate(t, f)
			_, err := runSanitize(f)
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 17 {
				t.Fatalf("expected drift %q to fail sanitize with exit 17, got err=%v", tc.name, err)
			}
		})
	}
}

func TestRunSandboxPreparationStagesPooledReuseWithoutPrebuiltManager(t *testing.T) {
	provider := &fastPathRecordingProvider{}
	runner := &Runner{
		provider: provider,
		cfg:      config.Config{EnvironmentRunner: config.EnvironmentRunnerConfig{AgentMode: "brain"}},
	}
	ctx, run := startRunnerRun(t.Context(), db.EnvironmentWork{ExternalID: "work_pooled_custom"})
	defer run.end(ctx, nil)
	launch, ready, err := runner.runSandboxPreparationStages(
		ctx, ctx, run,
		db.EnvironmentSandbox{UUID: "sbx-1"},
		"prov-1",
		false,
		true,
		&managedAgentLaunchPreparation{Session: db.Session{ExternalID: "ses_pooled"}, WorkDir: "/home/user"},
		&managedAgentRuntimeLaunch{CodeSessionID: "cse_1"},
		prebuiltSandboxInputs{rcloneLaunch: &rcloneFilestoreLaunch{ConfigPayload: []byte(`{"mounts":[]}`)}},
	)
	if err != nil || launch != nil || ready {
		t.Fatalf("runSandboxPreparationStages = (%+v, %t, %v), want (nil, false, nil)", launch, ready, err)
	}
	if len(provider.managerCommands) != 0 {
		t.Fatalf("unexpected manager start without prebuilt launch: %d", len(provider.managerCommands))
	}
}

type warmReuseSpyProvider struct {
	rcloneTestProvider
	commands []string
}

func (p *warmReuseSpyProvider) RunCommand(_ context.Context, _ string, req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	p.commands = append(p.commands, req.Command)
	return e2bruntime.CommandResult{ExitCode: 0}, nil
}

func TestWarmPoolReuseReappliesConfiguredPackageSources(t *testing.T) {
	provider := &warmReuseSpyProvider{}
	var cfg config.Config
	cfg.EnvironmentRunner.AgentMode = "brain"
	cfg.EnvironmentPackages.NPM.Registry = "https://npm.example.internal/"
	runner := &Runner{provider: provider, cfg: cfg}

	stages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{UUID: "sbx-warm"},
		"prov-warm-1",
		false,
		true,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
	)
	ctx, run := startRunnerRun(t.Context(), db.EnvironmentWork{ExternalID: "work_warm_pkg"})
	defer run.end(ctx, nil)
	if err := run.parallel(ctx, stages); err != nil {
		t.Fatalf("run.parallel() error = %v", err)
	}
	foundNPM := false
	for _, cmd := range provider.commands {
		if strings.Contains(cmd, "https://npm.example.internal/") {
			foundNPM = true
		}
	}
	if !foundNPM {
		t.Fatalf("warm pool reuse did not reapply configured npm package source; commands=%v", provider.commands)
	}
}

func TestPackageSourceWarmReapplicationPreservesBaselineFingerprint(t *testing.T) {
	root := t.TempDir()
	profileDir := filepath.Join(root, "etc/profile.d")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatal(err)
	}
	profileFile := filepath.Join(profileDir, "zz-oma-package-sources.sh")
	envFile := filepath.Join(root, "etc/environment")
	homeDir := filepath.Join(root, "home/user")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sources := config.EnvironmentPackageConfig{
		Go:  config.GoRegistryConfig{Proxy: "https://goproxy.example.internal"},
		PIP: config.PIPRegistryConfig{IndexURL: "https://pypi.example.internal/simple/"},
		NPM: config.NPMRegistryConfig{Registry: "https://npm.example.internal/"},
	}
	rawScript := packageSourcePersistScript(sources)
	patchedScript := strings.NewReplacer(
		packageSourceProfile, shellQuote(profileFile),
		"/etc/environment", shellQuote(envFile),
		"/etc/pip.conf", filepath.Join(root, "tmp/pip.conf"),
	).Replace(rawScript)

	runPersist := func(t *testing.T) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", patchedScript)
		cmd.Env = append(os.Environ(), "HOME="+homeDir, "NPM_CONFIG_USERCONFIG="+filepath.Join(homeDir, ".npmrc"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("persist script failed: %v\n%s", err, string(out))
		}
	}

	runPersist(t)
	baselineFile := filepath.Join(root, "run/oma-pool-baseline.sha256")
	if out, err := exec.Command("/bin/sh", "-c", writePoolBaselineCommandForRoot(root, baselineFile)).CombinedOutput(); err != nil {
		t.Fatalf("record cold baseline failed: %v\n%s", err, string(out))
	}
	expectedBytes, err := os.ReadFile(baselineFile)
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.TrimSpace(string(expectedBytes))

	for round := 1; round <= 2; round++ {
		if err := os.Remove(filepath.Join(homeDir, ".npmrc")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
		runPersist(t)
		if _, err := os.Stat(filepath.Join(homeDir, ".npmrc")); err != nil {
			t.Fatalf("warm round %d did not recreate home .npmrc: %v", round, err)
		}
		checkCmd := "set -eu\n" + poolBaselineFunctionsForRoot(root) + "\npool_compute_baseline_digest\n"
		out, err := exec.Command("/bin/sh", "-c", checkCmd).CombinedOutput()
		if err != nil {
			t.Fatalf("warm round %d baseline compute failed: %v\n%s", round, err, string(out))
		}
		if got := strings.TrimSpace(string(out)); got != expected {
			t.Fatalf("warm round %d baseline drifted after unchanged package source reapplication: got=%s want=%s", round, got, expected)
		}
	}
}

type versionlessWarmManagerProvider struct {
	rcloneTestProvider
	commands   []string
	writeCount int
	verifyErr  error
}

func (p *versionlessWarmManagerProvider) WriteFileFrom(_ context.Context, _ string, _ string, _ io.Reader) error {
	p.writeCount++
	return nil
}

func (p *versionlessWarmManagerProvider) RunCommand(_ context.Context, _ string, req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	p.commands = append(p.commands, req.Command)
	if p.verifyErr != nil {
		return e2bruntime.CommandResult{ExitCode: 1, Stderr: []byte("mismatch")}, nil
	}
	return e2bruntime.CommandResult{ExitCode: 0}, nil
}

func TestVersionlessManagerArtifactWarmHitVerifiesWithoutOverwriting(t *testing.T) {
	binaryPath := filepath.Join(t.TempDir(), "environment-manager")
	if err := os.WriteFile(binaryPath, []byte("fake-manager-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	artifacts := newManagerArtifactSource(config.EnvironmentManagerArtifactConfig{Path: binaryPath}, nil, nil)

	t.Run("matching checksum and symlink skips upload and overwrite", func(t *testing.T) {
		provider := &versionlessWarmManagerProvider{}
		runner := &Runner{provider: provider, managerArtifacts: artifacts, logger: slog.New(slog.DiscardHandler)}
		if err := runner.verifyWarmEnvironmentManager(t.Context(), "prov-warm-ok"); err != nil {
			t.Fatalf("verifyWarmEnvironmentManager() error = %v", err)
		}
		if provider.writeCount != 0 {
			t.Fatalf("warm verify uploaded manager %d times, want 0", provider.writeCount)
		}
		if len(provider.commands) != 1 || !strings.Contains(provider.commands[0], "readlink -f") || !strings.Contains(provider.commands[0], "sha256sum") || strings.Contains(provider.commands[0], "mv -f") || strings.Contains(provider.commands[0], "ln -s") {
			t.Fatalf("unexpected warm verify commands: %v", provider.commands)
		}
	})

	t.Run("mismatched warm machine fails cleanly instead of mutating binary", func(t *testing.T) {
		provider := &versionlessWarmManagerProvider{verifyErr: errors.New("checksum mismatch")}
		runner := &Runner{provider: provider, managerArtifacts: artifacts, logger: slog.New(slog.DiscardHandler)}
		if err := runner.verifyWarmEnvironmentManager(t.Context(), "prov-warm-bad"); !errors.Is(err, errEnvironmentManagerInstall) {
			t.Fatalf("verifyWarmEnvironmentManager() error = %v, want errEnvironmentManagerInstall", err)
		}
		if provider.writeCount != 0 {
			t.Fatalf("mismatched warm verify uploaded manager %d times, want 0", provider.writeCount)
		}
	})
}
