package environments

import (
	"context"
	"errors"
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
		"sync -f \"$mp\"",
		"mountpoint -q",
		"fusermount -u",
		"umount \"$@\"",
		"umount \"$target\"",
		"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 1 0 || exit 15",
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
	} {
		if strings.Contains(cmd, forbidden) {
			t.Fatalf("sanitize command must not contain unsafe %q: %s", forbidden, cmd)
		}
	}
	syncIdx := strings.Index(cmd, "sync_writable_mounts\n")
	unmountVerifyIdx := strings.Index(cmd, "if has_rclone_mount; then")
	rcloneKillIdx := strings.Index(cmd, "stop_pids_by_exe '/opt/rclone/rclone-filestore*' 1 0")
	if syncIdx >= unmountVerifyIdx || unmountVerifyIdx >= rcloneKillIdx {
		t.Fatalf("sanitize order must be sync_writable_mounts -> mount verify -> rclone stop: %s", cmd)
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
	if !strings.Contains(baselineCmd, "mount --bind "+poolReadonlyPythonPath) || !strings.Contains(baselineCmd, "mount -o remount,bind,ro "+poolReadonlyPythonPath) {
		t.Fatalf("baseline command must bind-remount preinstalled python readonly: %s", baselineCmd)
	}
}

func TestSandboxPoolCoordinatorCoalescesCreatesAndBroadcastsReturns(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	endCreate, ok := coord.TryBeginCreateWithLimit(key, 1)
	if !ok {
		t.Fatal("first TryBeginCreateWithLimit should succeed")
	}
	if _, ok := coord.TryBeginCreateWithLimit(key, 1); ok {
		t.Fatal("concurrent TryBeginCreateWithLimit for same key must be gated")
	}
	endCreate()

	woke := make(chan bool, 1)
	go func() {
		woke <- coord.WaitForReturn(context.Background(), key, 2*time.Second)
	}()
	time.Sleep(15 * time.Millisecond)
	coord.NotifyReturned(key)
	if !<-woke {
		t.Fatal("expected WaitForReturn to wake immediately on NotifyReturned")
	}
}

func TestSandboxPoolCoordinatorDoesNotLeakLiveCountAfterEvictionOrDestroy(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	var dbLive atomic.Int64
	countLive := func() (int, error) {
		return int(dbLive.Load()), nil
	}
	tryMiss := func() (db.SandboxPoolEntry, bool, error) {
		return db.SandboxPoolEntry{}, false, nil
	}
	for range 4 {
		_, hit, endCreate, err := coord.acquireOrClaimCreateWithPool(context.Background(), key, 2, 1, countLive, tryMiss, nil)
		if err != nil || hit || endCreate == nil {
			t.Fatalf("expected immediate create claim, got hit=%v endCreate=%v err=%v", hit, endCreate != nil, err)
		}
		dbLive.Add(1)
		endCreate()
		dbLive.Add(-1)
	}
	start := time.Now()
	_, hit, endCreate, err := coord.acquireOrClaimCreateWithPool(context.Background(), key, 2, 1, countLive, tryMiss, nil)
	elapsed := time.Since(start)
	if err != nil || hit || endCreate == nil {
		t.Fatalf("expected immediate create after pool drained, got hit=%v endCreate=%v err=%v", hit, endCreate != nil, err)
	}
	endCreate()
	if elapsed > 100*time.Millisecond {
		t.Fatalf("cold create stalled for %v after pool drained (leaked active count)", elapsed)
	}
}

func TestSandboxPoolCoordinatorWarmHandoffAndBoundedConcurrency(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	ends := make([]func(), 0, 4)
	for i := range 4 {
		end, ok := coord.TryBeginCreateWithLimit(key, 4)
		if !ok {
			t.Fatalf("TryBeginCreateWithLimit attempt %d failed", i)
		}
		ends = append(ends, end)
	}
	if _, ok := coord.TryBeginCreateWithLimit(key, 4); ok {
		t.Fatal("5th concurrent create should be rejected at limit 4")
	}
	for _, end := range ends {
		end()
	}

	var ready atomic.Bool
	got := make(chan db.SandboxPoolEntry, 1)
	go func() {
		entry, hit, _, err := coord.acquireOrClaimCreateWithPool(
			context.Background(),
			key,
			2,
			4,
			func() (int, error) { return 2, nil },
			func() (db.SandboxPoolEntry, bool, error) {
				if ready.Load() {
					return db.SandboxPoolEntry{UUID: "entry-warm", ProviderSandboxID: "sbx-warm"}, true, nil
				}
				return db.SandboxPoolEntry{}, false, nil
			},
			nil,
		)
		if err != nil || !hit {
			return
		}
		got <- entry
	}()
	deadline := time.Now().Add(time.Second)
	for !coord.HasWaiters(key) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !coord.HasWaiters(key) {
		t.Fatal("expected waiter to be registered")
	}
	ready.Store(true)
	coord.NotifyReturned(key)
	select {
	case entry := <-got:
		if entry.ProviderSandboxID != "sbx-warm" {
			t.Fatalf("got provider %q, want sbx-warm", entry.ProviderSandboxID)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for returned warm sandbox")
	}
}

func TestSandboxPoolCoordinatorEnforcesHardActiveCapAndCachesLiveCount(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	var liveQueries atomic.Int64
	ctx, cancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel()
	_, hit, endCreate, err := coord.acquireOrClaimCreateWithPool(
		ctx,
		key,
		2,
		2,
		func() (int, error) {
			liveQueries.Add(1)
			return 2, nil
		},
		func() (db.SandboxPoolEntry, bool, error) { return db.SandboxPoolEntry{}, false, nil },
		nil,
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded under hard active cap, got hit=%v endCreate=%v err=%v", hit, endCreate != nil, err)
	}
	if queries := liveQueries.Load(); queries > 3 {
		t.Fatalf("expected live count cache and backoff to limit DB queries, got %d", queries)
	}
}

func TestBuildSandboxPreparationStagesSkipsStaticBootstrapOnPoolReuse(t *testing.T) {
	runner := &Runner{managerArtifacts: &managerArtifactSource{}}
	reusedStages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{},
		"sbx-reused",
		false,
		true,
		false,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
	)
	var reusedNames []string
	for _, stage := range reusedStages {
		reusedNames = append(reusedNames, stage.name)
	}
	if strings.Join(reusedNames, ",") != "work_metadata,manager_start,filestore" {
		t.Fatalf("reused stages = %v, want [work_metadata manager_start filestore]", reusedNames)
	}
	parallelLeaseStages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{},
		"sbx-reused-fresh",
		false,
		true,
		true,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
	)
	var parallelLeaseNames []string
	for _, stage := range parallelLeaseStages {
		parallelLeaseNames = append(parallelLeaseNames, stage.name)
	}
	if strings.Join(parallelLeaseNames, ",") != "lease_extend,work_metadata,manager_start,filestore" {
		t.Fatalf("parallel lease stages = %v, want [lease_extend work_metadata manager_start filestore]", parallelLeaseNames)
	}
	coldStages := runner.buildSandboxPreparationStages(
		db.EnvironmentSandbox{},
		"sbx-cold",
		false,
		false,
		false,
		&managedAgentLaunchPreparation{},
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
		nil,
	)
	var coldNames []string
	for _, stage := range coldStages {
		coldNames = append(coldNames, stage.name)
	}
	if strings.Join(coldNames, ",") != "packages,manager_install,filestore" {
		t.Fatalf("cold stages = %v, want [packages manager_install filestore]", coldNames)
	}
}

func TestSandboxPoolCoordinatorSinglePollerSuppressesDBStormUnderHighConcurrency(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	var acquireCalls atomic.Int64
	var stealCalls atomic.Int64
	var liveCalls atomic.Int64
	ctx, cancel := context.WithTimeout(context.Background(), 650*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, _ = coord.acquireOrClaimCreateWithPool(
				ctx,
				key,
				10,
				2,
				func() (int, error) {
					liveCalls.Add(1)
					return 10, nil
				},
				func() (db.SandboxPoolEntry, bool, error) {
					acquireCalls.Add(1)
					return db.SandboxPoolEntry{}, false, nil
				},
				func() (db.SandboxPoolEntry, bool, error) {
					stealCalls.Add(1)
					return db.SandboxPoolEntry{}, false, nil
				},
			)
		}()
	}
	wg.Wait()
	if got := acquireCalls.Load(); got > 5 {
		t.Fatalf("50 concurrent waiters caused %d acquire DB calls in 650ms, want <= 5", got)
	}
	if got := stealCalls.Load(); got > 3 {
		t.Fatalf("50 concurrent waiters caused %d steal DB calls in 650ms, want <= 3", got)
	}
	if got := liveCalls.Load(); got > 4 {
		t.Fatalf("50 concurrent waiters caused %d live count DB calls in 650ms, want <= 4", got)
	}
}

func TestKeepSandboxPreparationLeaseSkipInitialRenewsOnTick(t *testing.T) {
	var calls atomic.Int32
	leaseCtx, stop, err := keepSandboxPreparationLeaseWithMode(t.Context(), 90*time.Millisecond, true, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("keepSandboxPreparationLeaseWithMode: %v", err)
	}
	defer stop()
	if got := calls.Load(); got != 0 {
		t.Fatalf("initial sync calls = %d, want 0", got)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("expected periodic lease renewal after ttl/3")
	}
	if leaseCtx.Err() != nil {
		t.Fatalf("unexpected lease cancel: %v", leaseCtx.Err())
	}
}

func TestNotifySandboxToolCallReadyCrossPodNATS(t *testing.T) {
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatalf("nats server: %v", err)
	}
	go srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats did not become ready")
	}
	pubConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect pub: %v", err)
	}
	defer pubConn.Close()
	subConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect sub: %v", err)
	}
	defer subConn.Close()

	podA := &Runner{notifications: subConn}
	podB := &Runner{notifications: pubConn}
	readySub := podA.beginSandboxToolCallReadyWait(t.Context(), "sbx-cross-pod-1")
	defer readySub.close()

	podB.NotifySandboxToolCallReadyLocalFirst("sbx-cross-pod-1")
	select {
	case <-readySub.natsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected cross-pod NATS wakeup for sandbox ready")
	}
}

func TestNotifyPoolReturnedCrossPodNATS(t *testing.T) {
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatalf("nats server: %v", err)
	}
	go srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats did not become ready")
	}
	pubConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect pub: %v", err)
	}
	defer pubConn.Close()
	subConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect sub: %v", err)
	}
	defer subConn.Close()

	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}
	podA := &Runner{notifications: subConn}
	podB := &Runner{notifications: pubConn}
	stopSub := podA.startPoolReturnSubscription()
	defer stopSub()
	_ = subConn.Flush()

	done := make(chan bool, 1)
	var polls atomic.Int32
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, hit, _, _ := podA.poolNotifier.acquireOrClaimCreateWithPool(
			ctx,
			key,
			1,
			1,
			func() (int, error) { return 1, nil },
			func() (db.SandboxPoolEntry, bool, error) {
				if polls.Add(1) >= 2 {
					return db.SandboxPoolEntry{UUID: "entry-1", ProviderSandboxID: "prov-1"}, true, nil
				}
				return db.SandboxPoolEntry{}, false, nil
			},
			func() (db.SandboxPoolEntry, bool, error) { return db.SandboxPoolEntry{}, false, nil },
		)
		done <- hit
	}()

	deadline := time.Now().Add(time.Second)
	for !podA.poolNotifier.HasWaiters(key) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	podB.notifyPoolReturned(key)
	select {
	case hit := <-done:
		if !hit {
			t.Fatal("expected waiter to acquire returned sandbox after cross-pod NATS notify")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected cross-pod NATS pool return wakeup")
	}
}

func TestCachedHasPendingDoesNotNegativeCache(t *testing.T) {
	var coord SandboxPoolCoordinator
	key := db.SandboxPoolKey{
		OrganizationUUID:  "org-1",
		WorkspaceUUID:     "ws-1",
		EnvironmentUUID:   "env-1",
		Template:          "tpl-1",
		NetworkPolicyHash: "net-1",
	}

	var calls atomic.Int32
	if coord.cachedHasPending(key, func() (int64, error) {
		calls.Add(1)
		return 0, nil
	}) {
		t.Fatal("first cachedHasPending() = true, want false")
	}
	if !coord.cachedHasPending(key, func() (int64, error) {
		calls.Add(1)
		return 2, nil
	}) {
		t.Fatal("second cachedHasPending() = false, want true without negative cache")
	}
	if !coord.cachedHasPending(key, func() (int64, error) {
		calls.Add(1)
		return 0, nil
	}) {
		t.Fatal("third cachedHasPending() = false, want positive cache hit")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("countPending calls = %d, want 2", got)
	}
}

func TestNotifySandboxToolCallReadyLocalFirstSkipsNATSWhenLocalHit(t *testing.T) {
	srv, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatalf("nats server: %v", err)
	}
	go srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("nats did not become ready")
	}
	pubConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect pub: %v", err)
	}
	defer pubConn.Close()
	subConn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("nats connect sub: %v", err)
	}
	defer subConn.Close()

	podA := &Runner{notifications: pubConn}
	podB := &Runner{notifications: subConn}
	localCh, unsubLocal := podA.toolCallReady.subscribe("sbx-local-hit")
	defer unsubLocal()
	remoteSub := podB.beginSandboxToolCallReadyWait(t.Context(), "sbx-local-hit")
	defer remoteSub.close()

	if !podA.NotifySandboxToolCallReadyLocalFirst("sbx-local-hit") {
		t.Fatal("expected local hit to return true")
	}
	select {
	case <-localCh:
	case <-time.After(time.Second):
		t.Fatal("expected local waiter wakeup")
	}
	_ = pubConn.Flush()
	select {
	case <-remoteSub.natsCh:
		t.Fatal("local hit must not publish redundant NATS message")
	case <-time.After(40 * time.Millisecond):
	}

	crossSub := podB.beginSandboxToolCallReadyWait(t.Context(), "sbx-remote-hit")
	defer crossSub.close()
	if podA.NotifySandboxToolCallReadyLocalFirst("sbx-remote-hit") {
		t.Fatal("expected remote miss to return false")
	}
	select {
	case <-crossSub.natsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected cross-pod NATS wakeup on local miss")
	}
}

func TestEnvironmentManagerShellCommandWithStdinFileUnlinksPayload(t *testing.T) {
	payloadPath := environmentManagerStartupPayloadPath("cse_abc/123")
	if payloadPath != "/tmp/oma-em-cse_abc_123.json" {
		t.Fatalf("payloadPath = %q", payloadPath)
	}
	var cfg config.Config
	cfg.EnvironmentRunner.AgentMode = "brain"
	cmd := environmentManagerShellCommandWithStdinFile("cse_abc", cfg, true, payloadPath)
	for _, want := range []string{
		"chmod 0600 '" + payloadPath + "'",
		"exec 3< '" + payloadPath + "'",
		"rm -f '" + payloadPath + "'",
		"<&3 3<&-",
		"> '/tmp/oma-em-cse_abc.log' 2>&1",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command missing %q:\n%s", want, cmd)
		}
	}
	if strings.Contains(cmd, "mkdir -p") {
		t.Fatalf("stdin file command should skip mkdir -p:\n%s", cmd)
	}
	if strings.Contains(cmd, "secret-token") {
		t.Fatalf("command must not embed payload secrets: %s", cmd)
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
	if kBase.NetworkPolicyHash != e2bruntime.NetworkPolicyHash(res) {
		t.Fatalf("base env hash drifted: %q", kBase.NetworkPolicyHash)
	}
	if kA.NetworkPolicyHash == kBase.NetworkPolicyHash || kA.NetworkPolicyHash == kB.NetworkPolicyHash {
		t.Fatalf("package config changes must isolate pool keys: base=%s a=%s b=%s", kBase.NetworkPolicyHash, kA.NetworkPolicyHash, kB.NetworkPolicyHash)
	}
}
