package environments

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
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
		"list_non_self_pids",
		"wait_pids_gone",
		"stop_pids_by_exe '*/environment-manager*' 1 2 || exit 11",
		"list_stray_pids",
		"readlink -f \"/proc/$pid/exe\"",
		"sync -f \"$mp\"",
		"mountpoint -q",
		"fusermount -u",
		"umount \"$target\"",
		"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 100 || exit 15",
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
	rcloneKillIdx := strings.Index(cmd, "stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 100")
	unmountVerifyIdx := strings.Index(cmd, "if grep -q ' fuse.rclone' /proc/mounts")
	if syncIdx >= rcloneKillIdx || rcloneKillIdx >= unmountVerifyIdx {
		t.Fatalf("sanitize order must be sync_writable_mounts -> rclone SIGTERM -> mount verify: %s", cmd)
	}
}

func TestSandboxQuiesceCoordinatorCancelInterruptsPendingGrace(t *testing.T) {
	var coord sandboxQuiesceCoordinator
	ctx, cleanup := coord.schedule("cs-1", context.Background())
	defer cleanup()
	coord.cancel("cs-1")
	select {
	case <-ctx.Done():
	default:
		t.Fatal("expected cancel to abort scheduled quiesce context")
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
	endCreate, ok := coord.TryBeginCreate(key)
	if !ok {
		t.Fatal("first TryBeginCreate should succeed")
	}
	if _, ok := coord.TryBeginCreate(key); ok {
		t.Fatal("concurrent TryBeginCreate for same key must be gated")
	}
	if coord.currentCreating(key) != 1 {
		t.Fatalf("currentCreating = %d, want 1", coord.currentCreating(key))
	}
	endCreate()
	if coord.currentCreating(key) != 0 {
		t.Fatalf("currentCreating after endCreate = %d, want 0", coord.currentCreating(key))
	}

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
		_, hit, endCreate, err := coord.AcquireOrClaimCreate(context.Background(), key, 2, countLive, tryMiss)
		if err != nil || hit || endCreate == nil {
			t.Fatalf("expected immediate create claim, got hit=%v endCreate=%v err=%v", hit, endCreate != nil, err)
		}
		dbLive.Add(1)
		endCreate()
		dbLive.Add(-1)
	}
	start := time.Now()
	_, hit, endCreate, err := coord.AcquireOrClaimCreate(context.Background(), key, 2, countLive, tryMiss)
	elapsed := time.Since(start)
	if err != nil || hit || endCreate == nil {
		t.Fatalf("expected immediate create after pool drained, got hit=%v endCreate=%v err=%v", hit, endCreate != nil, err)
	}
	endCreate()
	if elapsed > 100*time.Millisecond {
		t.Fatalf("cold create stalled for %v after pool drained (leaked active count)", elapsed)
	}
}
