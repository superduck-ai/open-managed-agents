package environments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/sandboxruntime"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

type sandboxAttributionInstruments struct {
	lifetimeMS   metric.Int64Counter
	poolAcquires metric.Int64Counter
	pauseActions metric.Int64Counter
}

var sandboxAttributionMetrics = telemetry.NewInstruments(func(meter metric.Meter) sandboxAttributionInstruments {
	return sandboxAttributionInstruments{
		lifetimeMS:   telemetry.Counter(meter, "oma.sandbox.lifetime.ms", "ms", "Attributed sandbox lifetime milliseconds by phase"),
		poolAcquires: telemetry.Counter(meter, "oma.sandbox.pool.acquisitions", "{sandbox}", "Sandbox pool acquisitions by outcome"),
		pauseActions: telemetry.Counter(meter, "oma.sandbox.pause.actions", "{pause}", "Explicit sandbox pause actions by reason"),
	}
})

func RecordSandboxAttributionDelta(ctx context.Context, delta db.SandboxPhaseDelta) {
	if delta.TotalMS() <= 0 {
		return
	}
	c := sandboxAttributionMetrics.Get().lifetimeMS
	for _, p := range []struct {
		name string
		ms   int64
	}{
		{db.SandboxPhasePreparing, delta.PreparingMS}, {db.SandboxPhaseToolExecuting, delta.ToolExecutingMS},
		{db.SandboxPhasePortServing, delta.PortServingMS}, {db.SandboxPhaseIdleRunning, delta.IdleRunningMS},
		{db.SandboxPhasePaused, delta.PausedMS}, {db.SandboxPhaseStopping, delta.StoppingMS},
	} {
		if p.ms > 0 {
			c.Add(ctx, p.ms, metric.WithAttributes(attribute.String("oma.sandbox.phase", p.name)))
		}
	}
}

func recordSandboxPauseAction(ctx context.Context, reason string) {
	sandboxAttributionMetrics.Get().pauseActions.Add(ctx, 1, metric.WithAttributes(attribute.String("oma.pause.reason", reason)))
}

type sandboxQuiesceCoordinator struct {
	shards [64]sync.Mutex
}

func (c *sandboxQuiesceCoordinator) lock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &c.shards[h.Sum32()%uint32(len(c.shards))]
}

func canPoolSessionResources(resources []db.SessionResource) bool {
	for _, r := range resources {
		if r.ResourceType == sessionresource.GitRepositoryType {
			return false
		}
	}
	return true
}

func sandboxPoolKeyFor(work db.EnvironmentWork, env db.Environment, resolution e2bruntime.Resolution) db.SandboxPoolKey {
	policyHash := e2bruntime.NetworkPolicyHash(resolution)
	if manifest, provision, err := buildPackageManifest(env.Config); err == nil && provision && len(manifest) > 0 {
		sum := sha256.Sum256(append([]byte(policyHash+"|"), manifest...))
		policyHash = hex.EncodeToString(sum[:])
	}
	return db.SandboxPoolKey{
		OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
		EnvironmentUUID: work.EnvironmentUUID, Template: resolution.Template,
		NetworkPolicyHash: policyHash,
	}
}

const (
	poolBaselineFilePath           = "/run/oma-pool-baseline.sha256"
	poolReadonlyPythonPath         = "/home/user/.local/share/oma/python"
	poolDefaultConcurrentCreates   = 2
	poolDefaultActiveCap           = 10
	poolWaitBaseInterval           = 250 * time.Millisecond
	poolWaitMaxInterval            = 1500 * time.Millisecond
	poolFollowerWaitInterval       = 2 * time.Second
	poolPendingCacheTTL            = 200 * time.Millisecond
	poolCreateFailureBackoff       = 2 * time.Second
	poolCrossPodWarmLease          = 10 * time.Second
	poolCrossPodWarmMinRemaining   = 5 * time.Second
	poolFreshReleaseParallelWindow = 8 * time.Second
	poolKillTimeout                = 30 * time.Second
	sandboxPoolReturnedSubject     = "oma.pool.returned"
	sandboxToolCallReadyFlushTime  = 2 * time.Second
)

var pauseRetryDelays = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

func poolBaselineDigestSnippet() string {
	return `{ [ -f /var/lib/dpkg/status ] && stat -c '%s|%Y|%Z' /var/lib/dpkg/status; { find /usr/local/bin /opt/env-runner -maxdepth 2 -printf '%p|%y|%s|%T@\n' 2>/dev/null; find /usr/local/lib /usr/lib/node_modules /usr/lib/python3/dist-packages -maxdepth 1 -printf '%p|%y|%s|%T@\n' 2>/dev/null; true; } | LC_ALL=C sort; } | sha256sum | cut -d ' ' -f 1`
}

func writePoolBaselineCommand() string {
	return "set -eu\nmkdir -p /run\n" +
		`if [ -d ` + poolReadonlyPythonPath + ` ] && ! awk '$2 == "` + poolReadonlyPythonPath + `" { found=1 } END { exit !found }' /proc/mounts 2>/dev/null; then
  mount --bind ` + poolReadonlyPythonPath + ` ` + poolReadonlyPythonPath + ` 2>/dev/null && { mount -o remount,bind,ro ` + poolReadonlyPythonPath + ` 2>/dev/null || umount ` + poolReadonlyPythonPath + ` 2>/dev/null || true; }
fi
printf '%s\n' "$(` + poolBaselineDigestSnippet() + `)" > ` + poolBaselineFilePath + `.tmp && mv -f ` + poolBaselineFilePath + `.tmp ` + poolBaselineFilePath + "\n"
}

func sandboxSanitizeCommand() string {
	return `set -eu
pid1_exe=""; pid1_exe_loaded=0; baseline_pid=""; clean_bg_pid=""
load_pid1_exe() { [ "$pid1_exe_loaded" = "0" ] && { pid1_exe=$(readlink -f /proc/1/exe 2>/dev/null || true); pid1_exe_loaded=1; }; }
list_non_self_pids() {
  keep_pids=" 1 "; cur=$$
  while [ -n "$cur" ] && [ "$cur" -gt 1 ]; do
    case "$keep_pids" in *" $cur "*) break ;; esac
    keep_pids="$keep_pids$cur "
    IFS= read -r stat_line < "/proc/$cur/stat" 2>/dev/null || break
    rest=${stat_line##*') '}; set -- $rest; cur=${2:-0}
  done
  non_self_pids=""
  for d in /proc/[0-9]*; do
    p=${d#/proc/}
    case "$keep_pids" in *" $p "*) continue ;; esac
    IFS= read -r stat_line < "$d/stat" 2>/dev/null || continue
    rest=${stat_line##*') '}; set -- $rest; pp=${2:-0}
    [ "$pp" = "2" ] || [ "$p" = "2" ] || [ "$pp" = "$$" ] && continue
    [ -n "$baseline_pid" ] && { [ "$p" = "$baseline_pid" ] || [ "$pp" = "$baseline_pid" ]; } && continue
    [ -n "$clean_bg_pid" ] && { [ "$p" = "$clean_bg_pid" ] || [ "$pp" = "$clean_bg_pid" ]; } && continue
    non_self_pids="$non_self_pids $p"
  done
}
wait_pids_gone() {
  pids="$1"; tries="$2"; n=0; total=$((15 + tries))
  while [ "$n" -lt "$total" ]; do
    n=$((n+1))
    if [ "$n" -gt 15 ]; then if [ "$n" -le 40 ]; then sleep 0.002; else sleep 0.01; fi; fi
    alive=""
    for p in $pids; do [ -d "/proc/$p" ] && alive="$alive $p"; done
    [ -n "$alive" ] || return 0; pids="$alive"
  done
  return 1
}
list_non_self_pids; cached_em_pids=""; cached_rclone_pids=""; cached_stray_pids=""
for pid in $non_self_pids; do
  [ -e "/proc/$pid" ] || continue
  exe=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
  [ -n "$exe" ] || exe=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | awk '{print $1}' || true)
  case "$exe" in
    */environment-manager*) cached_em_pids="$cached_em_pids $pid" ;;
    /opt/rclone/rclone-filestore*) cached_rclone_pids="$cached_rclone_pids $pid" ;;
    /usr/local/bin/envd*) ;;
    *) load_pid1_exe; [ -n "$pid1_exe" ] && [ "$exe" = "$pid1_exe" ] && continue; cached_stray_pids="$cached_stray_pids $pid" ;;
  esac
done
stop_pids_by_exe() {
  case "$1" in '*/environment-manager*') pids="$cached_em_pids" ;; '/opt/rclone/rclone-filestore*') pids="$cached_rclone_pids" ;; *) pids="" ;; esac
  [ -n "$pids" ] || return 0
  kill -TERM $pids 2>/dev/null || true
  wait_pids_gone "$pids" "$3" && return 0
  [ "$2" = "1" ] && { kill -KILL $pids 2>/dev/null || true; wait_pids_gone "$pids" 100 && return 0; }
  return 1
}
[ -f ` + poolBaselineFilePath + ` ] && { ( IFS= read -r expected < ` + poolBaselineFilePath + `; [ "$(` + poolBaselineDigestSnippet() + `)" = "$expected" ] ) & baseline_pid=$!; }
stop_pids_by_exe '*/environment-manager*' 1 0 || exit 11
list_stray_pids() {
  load_pid1_exe; list_non_self_pids
  for pid in $non_self_pids; do
    [ -e "/proc/$pid" ] || continue
    exe=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
    [ -n "$pid1_exe" ] && [ "$exe" = "$pid1_exe" ] && continue
    case "$exe" in /opt/rclone/rclone-filestore*|/usr/local/bin/envd*) continue ;; esac
    printf '%s\n' "$pid"
  done
}
if [ -n "$cached_stray_pids" ]; then
  kill -TERM $cached_stray_pids 2>/dev/null || true
  if ! wait_pids_gone "$cached_stray_pids" 1; then kill -KILL $cached_stray_pids 2>/dev/null || true; wait_pids_gone "$cached_stray_pids" 50 || true; fi
  [ -z "$(list_stray_pids)" ] || exit 12
fi
clean_dir() { d="$1"; s1="${2:-}"; s2="${3:-}"; [ -d "$d" ] || return 0; for item in "$d"/* "$d"/.[!.]* "$d"/..?*; do [ -e "$item" ] || [ -L "$item" ] || continue; n=${item##*/}; [ "$n" = "$s1" ] || [ "$n" = "$s2" ] && continue; rm -rf -- "$item"; done; }
(
  py_ro=0
  if [ -d ` + poolReadonlyPythonPath + ` ]; then while read -r _ mp _ opts _; do [ "$mp" = "` + poolReadonlyPythonPath + `" ] && case ",$opts," in *,ro,*) py_ro=1; break ;; esac; done < /proc/mounts; fi
  if [ "$py_ro" != "1" ]; then
    [ -d ` + poolReadonlyPythonPath + ` ] && { find ` + poolReadonlyPythonPath + ` -mindepth 4 -maxdepth 4 -print0 2>/dev/null | xargs -0 -r -P 4 rm -rf -- 2>/dev/null || true; }
    [ -d /home/user/.local ] && rm -rf /home/user/.local
  fi
  clean_dir /root .claude; clean_dir /root/.claude skills
  clean_dir /tmp rclone-mounts rclone-mount-config.json; clean_dir /home/user .local
  [ "$py_ro" = "1" ] && { clean_dir /home/user/.local share; clean_dir /home/user/.local/share oma; clean_dir /home/user/.local/share/oma python; }
  clean_dir /var/tmp; clean_dir /dev/shm; clean_dir /workspace
) & clean_bg_pid=$!
sync_writable_mounts() { while read -r _ mp fstype opts _; do case "$fstype" in fuse.rclone*) case ",$opts," in *,ro,*) ;; *) sync -f "$mp" ;; esac ;; esac; done < /proc/mounts; }
sync_writable_mounts
unmount_once() { target="$1"; umount "$target" 2>/dev/null || fusermount3 -u "$target" 2>/dev/null || fusermount -u "$target" 2>/dev/null; }
unmount_strict() {
  target="$1"; u=0
  while [ "$u" -lt 200 ]; do
    u=$((u+1)); unmount_once "$target" && return 0; ! mountpoint -q "$target" 2>/dev/null && return 0
    if [ "$u" -le 100 ]; then sleep 0.002; else sleep 0.01; fi
  done
  printf 'unmount_strict failed: %s\n' "$target" >&2; return 1
}
has_rclone_mount() { while read -r _ _ fstype _; do case "$fstype" in fuse.rclone*) return 0 ;; esac; done < /proc/mounts; return 1; }
set --; while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) set -- "$@" "$mp" ;; esac; done < /proc/mounts
if [ "$#" -gt 0 ] && ! umount "$@" 2>/dev/null; then
  unmount_pids=""
  while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) unmount_strict "$mp" & unmount_pids="$unmount_pids $!" ;; esac; done < /proc/mounts
  for upid in $unmount_pids; do wait "$upid" || exit 13; done
fi
if has_rclone_mount; then
  while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) unmount_strict "$mp" || exit 14 ;; esac; done < /proc/mounts
  has_rclone_mount && exit 16
fi
stop_pids_by_exe '/opt/rclone/rclone-filestore*' 1 0 || exit 15
mountpoint -q /mnt/memory 2>/dev/null && { unmount_strict /mnt/memory || exit 18; }
{ rm -rf -- /tmp/rclone-mounts /tmp/rclone-mount-config.json /mnt/memory /mnt/session; clean_dir /root/.claude/skills; } & rm_rclone_pid=$!
wait "$rm_rclone_pid" "$clean_bg_pid"
[ -d /home/user ] && [ -d /tmp ] && [ -d /var/tmp ] && [ -d /dev/shm ] && [ -d /root/.claude/skills ] || mkdir -p /home/user /tmp /var/tmp /dev/shm /root/.claude/skills
[ -z "$baseline_pid" ] || wait "$baseline_pid" || exit 17
`
}

type poolKeyState struct {
	waiters       []chan struct{}
	polling       bool
	pollCooldown  time.Time
	creating      int
	pendingUntil  time.Time
	createBackoff time.Time
}

type SandboxPoolCoordinator struct {
	mu   sync.Mutex
	keys map[db.SandboxPoolKey]*poolKeyState
}

func (c *SandboxPoolCoordinator) stateLocked(key db.SandboxPoolKey) *poolKeyState {
	if c.keys == nil {
		c.keys = make(map[db.SandboxPoolKey]*poolKeyState)
	}
	if st := c.keys[key]; st != nil {
		return st
	}
	st := &poolKeyState{}
	c.keys[key] = st
	return st
}

func (c *SandboxPoolCoordinator) pruneLocked(key db.SandboxPoolKey, now time.Time) {
	if st := c.keys[key]; st != nil && len(st.waiters) == 0 && !st.polling && st.creating == 0 &&
		!now.Before(st.pollCooldown) && !now.Before(st.pendingUntil) && !now.Before(st.createBackoff) {
		delete(c.keys, key)
	}
}

func popWaiterLocked(st *poolKeyState) chan struct{} {
	if len(st.waiters) == 0 {
		return nil
	}
	head := st.waiters[0]
	st.waiters = st.waiters[1:]
	return head
}

func (c *SandboxPoolCoordinator) HasWaiters(key db.SandboxPoolKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.keys[key] != nil && len(c.keys[key].waiters) > 0
}

func (c *SandboxPoolCoordinator) RecordCreateFailure(key db.SandboxPoolKey, backoff time.Duration) {
	if backoff <= 0 {
		return
	}
	c.mu.Lock()
	c.stateLocked(key).createBackoff = time.Now().Add(backoff)
	c.mu.Unlock()
}

func (c *SandboxPoolCoordinator) NotifyReturned(key db.SandboxPoolKey) {
	c.mu.Lock()
	var head chan struct{}
	if st := c.keys[key]; st != nil {
		st.pollCooldown = time.Time{}
		head = popWaiterLocked(st)
		c.pruneLocked(key, time.Now())
	}
	c.mu.Unlock()
	if head != nil {
		close(head)
	}
}

func (c *SandboxPoolCoordinator) TryBeginCreateWithLimit(key db.SandboxPoolKey, limit int) (func(), bool) {
	c.mu.Lock()
	st := c.stateLocked(key)
	if st.creating >= max(limit, 1) {
		c.mu.Unlock()
		return nil, false
	}
	st.creating++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if st := c.keys[key]; st != nil && st.creating > 0 {
				st.creating--
			}
			c.mu.Unlock()
			c.NotifyReturned(key)
		})
	}, true
}

func (c *SandboxPoolCoordinator) cachedHasPending(key db.SandboxPoolKey, fetch func() (int64, error)) bool {
	c.mu.Lock()
	if st := c.keys[key]; st != nil && time.Now().Before(st.pendingUntil) {
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	n, err := fetch()
	if err != nil || n <= 0 {
		return false
	}
	c.mu.Lock()
	c.stateLocked(key).pendingUntil = time.Now().Add(poolPendingCacheTTL)
	c.mu.Unlock()
	return true
}

func (c *SandboxPoolCoordinator) WaitForReturn(ctx context.Context, key db.SandboxPoolKey, maxWait time.Duration) bool {
	if maxWait <= 0 {
		return false
	}
	ch := make(chan struct{})
	c.mu.Lock()
	st := c.stateLocked(key)
	st.waiters = append(st.waiters, ch)
	c.mu.Unlock()
	return c.awaitWaiter(ctx, key, ch, maxWait)
}

func (c *SandboxPoolCoordinator) awaitWaiter(ctx context.Context, key db.SandboxPoolKey, ch chan struct{}, maxWait time.Duration) bool {
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	woke := false
	select {
	case <-ch:
		woke = true
	case <-ctx.Done():
	case <-timer.C:
	}
	c.mu.Lock()
	if st := c.keys[key]; st != nil {
		for i, item := range st.waiters {
			if item == ch {
				st.waiters = append(st.waiters[:i], st.waiters[i+1:]...)
				break
			}
		}
		c.pruneLocked(key, time.Now())
	}
	c.mu.Unlock()
	return woke
}

func (c *SandboxPoolCoordinator) acquireOrClaimCreateWithPool(
	ctx context.Context, key db.SandboxPoolKey, activeCap, maxCreates int,
	countLive func() (int, error),
	tryAcquire, trySteal func() (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), error) {
	if activeCap <= 0 {
		activeCap = poolDefaultActiveCap
	}
	maxCreates = max(maxCreates, 1)
	waitInterval := poolWaitBaseInterval
	for {
		sleep := poolFollowerWaitInterval
		var waitCh chan struct{}
		c.mu.Lock()
		st := c.stateLocked(key)
		isLeader, cooldown := false, time.Duration(0)
		if !st.polling {
			if rem := time.Until(st.pollCooldown); rem > 0 {
				cooldown = rem
			} else {
				st.polling, isLeader = true, true
			}
		}
		if !isLeader {
			waitCh = make(chan struct{})
			st.waiters = append(st.waiters, waitCh)
		}
		c.mu.Unlock()
		if isLeader {
			entry, hit, endCreate, backoff, err := c.pollPoolAsLeader(key, activeCap, maxCreates, countLive, tryAcquire, trySteal)
			done := err != nil || hit || endCreate != nil
			if !done {
				sleep = waitInterval
				if backoff > 0 && backoff < sleep {
					sleep = backoff
				}
			}
			c.mu.Lock()
			var head chan struct{}
			st := c.stateLocked(key)
			st.polling = false
			if done {
				st.pollCooldown = time.Time{}
				head = popWaiterLocked(st)
			} else {
				st.pollCooldown = time.Now().Add(sleep)
				waitCh = make(chan struct{})
				st.waiters = append(st.waiters, waitCh)
			}
			c.pruneLocked(key, time.Now())
			c.mu.Unlock()
			if head != nil {
				close(head)
			}
			if done {
				return entry, hit, endCreate, err
			}
		} else if cooldown > 0 {
			sleep = max(cooldown, poolWaitBaseInterval)
		}
		if c.awaitWaiter(ctx, key, waitCh, sleep) {
			waitInterval = poolWaitBaseInterval
			continue
		}
		if ctx.Err() != nil {
			c.NotifyReturned(key)
			return db.SandboxPoolEntry{}, false, nil, ctx.Err()
		}
		waitInterval = min(waitInterval*2, poolWaitMaxInterval)
	}
}

func (c *SandboxPoolCoordinator) pollPoolAsLeader(
	key db.SandboxPoolKey, activeCap, maxCreates int,
	countLive func() (int, error),
	tryAcquire, trySteal func() (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), time.Duration, error) {
	if entry, hit, err := tryAcquire(); err != nil || hit {
		return entry, hit, nil, 0, err
	}
	dbLive, err := countLive()
	if err != nil {
		return db.SandboxPoolEntry{}, false, nil, 0, err
	}
	c.mu.Lock()
	creating, backoff := 0, time.Duration(0)
	if st := c.keys[key]; st != nil {
		creating, backoff = st.creating, max(time.Until(st.createBackoff), 0)
	}
	c.mu.Unlock()
	if creating+dbLive < activeCap && backoff == 0 {
		if endCreate, ok := c.TryBeginCreateWithLimit(key, min(maxCreates, activeCap-dbLive)); ok {
			return db.SandboxPoolEntry{}, false, endCreate, 0, nil
		}
	}
	if trySteal != nil {
		if stolen, ok, stealErr := trySteal(); stealErr != nil || ok {
			return stolen, ok, nil, 0, stealErr
		}
	}
	return db.SandboxPoolEntry{}, false, nil, backoff, nil
}

func (r *Runner) poolActiveCap() int {
	if capVal := r.cfg.SandboxLifecycle.PoolMaxActivePerEnv; capVal > 0 {
		return capVal
	}
	return max(r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv*5, poolDefaultActiveCap)
}

func (r *Runner) sandboxTimeout() time.Duration {
	if r.cfg.E2B.SandboxTimeout > 0 {
		return r.cfg.E2B.SandboxTimeout
	}
	return 20 * time.Second
}

func (r *Runner) resolvePoolKeyForSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (db.SandboxPoolKey, bool) {
	if providerID != "" {
		if raw, ok := r.poolKeys.Load(providerID); ok {
			key, ok := raw.(db.SandboxPoolKey)
			return key, ok
		}
	}
	if r == nil || r.db == nil || sandbox.PoolEntryUUID == nil || *sandbox.PoolEntryUUID == "" {
		return db.SandboxPoolKey{}, false
	}
	key, found, err := r.db.GetSandboxPoolKeyByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, *sandbox.PoolEntryUUID)
	if err == nil && found && providerID != "" {
		r.poolKeys.Store(providerID, key)
	}
	return key, err == nil && found
}

type provisionedSandboxResult struct {
	providerSandboxID   string
	reusedFromPool      bool
	deferredLeaseExtend bool
}

func (r *Runner) provisionOrAcquireProviderSandbox(
	ctx context.Context, record *db.EnvironmentSandbox, env db.Environment,
	work *db.EnvironmentWork, resolution e2bruntime.Resolution, poolable bool,
) (provisionedSandboxResult, error) {
	key := sandboxPoolKeyFor(*work, env, resolution)
	var endCreate func()
	if poolable && r.cfg.SandboxLifecycle.PoolEnabled && r.cfg.EnvironmentRunner.AgentMode == "brain" {
		ttl, deferred := r.sandboxTimeout(), false
		maxCreates := r.cfg.SandboxLifecycle.PoolMaxConcurrentCreates
		if maxCreates <= 0 {
			maxCreates = poolDefaultConcurrentCreates
		}
		tryAcquire := func() (db.SandboxPoolEntry, bool, error) {
			for range 4 {
				candidate, ok, err := r.db.AcquirePooledSandbox(ctx, key, record.UUID)
				if err != nil || !ok {
					return db.SandboxPoolEntry{}, false, err
				}
				if candidate.LastReleasedAt != nil && time.Since(*candidate.LastReleasedAt) < poolFreshReleaseParallelWindow {
					deferred = true
					return candidate, true, nil
				}
				if setErr := r.provider.SetTimeout(ctx, candidate.ProviderSandboxID, ttl); setErr != nil {
					if errors.Is(setErr, sandboxruntime.ErrSandboxNotFound) {
						_ = r.db.MarkPoolSandboxDestroyedByProviderID(ctx, candidate.OrganizationUUID, candidate.WorkspaceUUID, candidate.ProviderSandboxID)
						continue
					}
					_ = r.db.MarkPoolSandboxDraining(ctx, candidate.OrganizationUUID, candidate.WorkspaceUUID, candidate.ProviderSandboxID)
					return db.SandboxPoolEntry{}, false, setErr
				}
				return candidate, true, nil
			}
			return db.SandboxPoolEntry{}, false, nil
		}
		entry, hit, claimEnd, err := r.poolNotifier.acquireOrClaimCreateWithPool(
			ctx, key, r.poolActiveCap(), maxCreates,
			func() (int, error) { n, err := r.db.CountLivePooledSandboxesForKey(ctx, key); return int(n), err },
			tryAcquire,
			func() (db.SandboxPoolEntry, bool, error) { return r.stealPausedSandboxForPool(ctx, key, *record, ttl) },
		)
		if err != nil {
			return provisionedSandboxResult{}, err
		}
		if hit {
			sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String("reused")))
			record.PoolEntryUUID = &entry.UUID
			r.poolKeys.Store(entry.ProviderSandboxID, key)
			return provisionedSandboxResult{providerSandboxID: entry.ProviderSandboxID, reusedFromPool: true, deferredLeaseExtend: deferred}, nil
		}
		endCreate = claimEnd
	}
	_ = r.db.MarkSandboxPreparingStarted(ctx, record.OrganizationUUID, record.WorkspaceUUID, record.UUID)
	sandbox, createErr := r.provider.Create(ctx, env, work, resolution)
	if createErr != nil {
		if endCreate != nil {
			r.poolNotifier.RecordCreateFailure(key, poolCreateFailureBackoff)
			endCreate()
		}
		return provisionedSandboxResult{}, createErr
	}
	if endCreate != nil {
		defer endCreate()
		if sandbox.ID != "" {
			if entry, err := r.db.RegisterLeasedPoolSandbox(ctx, key, sandbox.ID, record.UUID); err == nil {
				record.PoolEntryUUID = &entry.UUID
				r.poolKeys.Store(sandbox.ID, key)
			}
			sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String("created")))
		}
	}
	return provisionedSandboxResult{providerSandboxID: sandbox.ID}, nil
}

func (r *Runner) recordPoolBaselineIfNeeded(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID string, reusedFromPool bool) error {
	if reusedFromPool || record.PoolEntryUUID == nil || *record.PoolEntryUUID == "" || providerSandboxID == "" {
		return nil
	}
	return r.runSandboxCommand(ctx, providerSandboxID, writePoolBaselineCommand(), max(r.cfg.E2B.RequestTimeout, 30*time.Second))
}

func (r *Runner) stealPausedSandboxForPool(ctx context.Context, key db.SandboxPoolKey, newRecord db.EnvironmentSandbox, ttl time.Duration) (db.SandboxPoolEntry, bool, error) {
	for range 2 {
		stolen, _, claimed, err := r.db.ClaimPausedSandboxForPoolSteal(ctx, key)
		if err != nil || !claimed || stolen.ProviderSandboxID == nil || *stolen.ProviderSandboxID == "" {
			return db.SandboxPoolEntry{}, false, err
		}
		if _, _, ok, _ := r.sanitizeAndReleaseSandbox(ctx, stolen, *stolen.ProviderSandboxID, ttl, -1, false); !ok {
			continue
		}
		entry, ok, acquireErr := r.db.AcquirePooledSandbox(ctx, key, newRecord.UUID)
		if acquireErr == nil && ok {
			return entry, true, nil
		}
		r.notifyPoolReturned(key)
		return db.SandboxPoolEntry{}, false, acquireErr
	}
	return db.SandboxPoolEntry{}, false, nil
}

type toolCallReadyCoordinator struct {
	mu      sync.Mutex
	waiters map[string]chan struct{}
}

func (c *toolCallReadyCoordinator) subscribe(id string) (<-chan struct{}, func()) {
	c.mu.Lock()
	if c.waiters == nil {
		c.waiters = make(map[string]chan struct{})
	}
	ch := c.waiters[id]
	if ch == nil {
		ch = make(chan struct{})
		c.waiters[id] = ch
	}
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		if c.waiters[id] == ch {
			delete(c.waiters, id)
		}
		c.mu.Unlock()
	}
}

func (c *toolCallReadyCoordinator) notify(id string) bool {
	c.mu.Lock()
	ch := c.waiters[id]
	delete(c.waiters, id)
	c.mu.Unlock()
	if ch != nil {
		close(ch)
		return true
	}
	return false
}

func (r *Runner) startPoolReturnSubscription() func() {
	if r == nil || r.notifications == nil {
		return func() {}
	}
	sub, err := r.notifications.Subscribe(sandboxPoolReturnedSubject, func(msg *nats.Msg) {
		var key db.SandboxPoolKey
		if json.Unmarshal(msg.Data, &key) == nil && key.EnvironmentUUID != "" {
			r.poolNotifier.NotifyReturned(key)
		}
	})
	if err != nil || sub == nil {
		return func() {}
	}
	return func() { _ = sub.Unsubscribe() }
}

func (r *Runner) publishNotification(subject string, payload []byte, warnMsg, idField, idVal string) bool {
	if r == nil || r.notifications == nil {
		return false
	}
	if err := r.notifications.Publish(subject, payload); err != nil {
		if r.logger != nil {
			r.logger.Warn(warnMsg, idField, idVal, "error", err)
		}
		return false
	}
	return true
}

func (r *Runner) notifyPoolReturned(key db.SandboxPoolKey) {
	if r == nil {
		return
	}
	r.poolNotifier.NotifyReturned(key)
	if payload, err := json.Marshal(key); err == nil {
		r.publishNotification(sandboxPoolReturnedSubject, payload, "sandbox pool return notification failed", "environment_id", key.EnvironmentUUID)
	}
}

func (r *Runner) NotifySandboxToolCallReadyLocalFirst(sandboxUUID string) bool {
	if r == nil || sandboxUUID == "" {
		return false
	}
	if r.toolCallReady.notify(sandboxUUID) {
		return true
	}
	r.publishNotification("oma.sbx."+sandboxUUID+".ready", nil, "sandbox tool call ready notification failed", "sandbox_id", sandboxUUID)
	return false
}

func (r *Runner) QuiesceSessionSandbox(ctx context.Context, code db.CodeSession) error {
	if r == nil || !r.cfg.SandboxLifecycle.IdlePauseEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return nil
	}
	mu := r.quiesce.lock(code.UUID)
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	sandbox, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if sandbox.State != "running" || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return nil
	}
	providerID := *sandbox.ProviderSandboxID
	poolKey, hasPoolKey := r.resolvePoolKeyForSandbox(ctx, sandbox, providerID)
	if r.cfg.SandboxLifecycle.PoolEnabled && hasPoolKey && sandbox.PoolEntryUUID != nil && *sandbox.PoolEntryUUID != "" {
		hasWaiter := r.poolNotifier.HasWaiters(poolKey) || r.poolNotifier.cachedHasPending(poolKey, func() (int64, error) {
			return r.db.CountPendingCreatingSandboxesForKey(ctx, poolKey)
		})
		if hasWaiter {
			if released, err := r.ReleaseSandboxToPool(ctx, sandbox); released || err != nil {
				return err
			}
		}
	}
	_, paused, err := r.db.TryPauseSandboxIfIdle(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !paused {
		return err
	}
	if r.publishNotification("oma.sbx."+sandbox.UUID+".paused", nil, "sandbox pause notification failed", "sandbox_id", sandbox.UUID) {
		flushCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_ = r.notifications.FlushWithContext(flushCtx)
		cancel()
	}
	if err := r.pauseProviderWithRetry(ctx, sandbox, providerID); err != nil {
		if latest, getErr := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID); getErr == nil && latest.State == "running" {
			return nil
		}
		r.destroyPoolSandbox(ctx, sandbox, providerID, "destroy sandbox that failed pause", "pause_failed", err)
		return err
	}
	if latest, err := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID); err == nil && latest.State == "running" {
		if setErr := r.provider.SetTimeout(context.WithoutCancel(ctx), providerID, r.sandboxTimeout()); setErr != nil {
			r.logger.WarnContext(ctx, "extend woken sandbox lease after pause race", "sandbox_id", sandbox.UUID, "error", setErr)
		}
		return nil
	}
	recordSandboxPauseAction(ctx, "tool_quiescent")
	if hasPoolKey {
		r.notifyPoolReturned(poolKey)
	}
	return nil
}

func (r *Runner) pauseProviderWithRetry(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) error {
	var lastErr error
	for attempt := 0; attempt <= len(pauseRetryDelays); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(pauseRetryDelays[attempt-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			if latest, err := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID); err == nil && latest.State != "paused" {
				return nil
			}
		}
		err := r.provider.Pause(ctx, providerID)
		if err == nil || errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func (r *Runner) sanitizeAndReleaseSandbox(
	ctx context.Context, sandbox db.EnvironmentSandbox, providerID string,
	ttl time.Duration, maxIdle int, warmLeaseCheck bool,
) (db.SandboxPoolEntry, []db.SandboxPoolEntry, bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(r.cfg.E2B.RequestTimeout*2, 60*time.Second))
	defer cancel()
	fail := func(msg string, err error) (db.SandboxPoolEntry, []db.SandboxPoolEntry, bool, error) {
		r.destroyPoolSandbox(cleanupCtx, sandbox, providerID, msg, "pool_sanitize_failed", err)
		return db.SandboxPoolEntry{}, nil, false, nil
	}
	if sandbox.State != "running" || sandbox.LeaseExpiresAt == nil || sandbox.LeaseExpiresAt.Sub(time.Now()) < min(ttl/2, 15*time.Second) {
		if err := r.provider.SetTimeout(cleanupCtx, providerID, ttl); err != nil {
			return fail("destroy sandbox that failed pool resume", err)
		}
		nextLease := time.Now().UTC().Add(ttl)
		sandbox.LeaseExpiresAt = &nextLease
	}
	if err := r.runSandboxCommand(cleanupCtx, providerID, sandboxSanitizeCommand(), max(r.cfg.E2B.RequestTimeout, 30*time.Second)); err != nil {
		return fail("destroy sandbox that failed pool sanitize", err)
	}
	if warmLeaseCheck && (sandbox.LeaseExpiresAt == nil || sandbox.LeaseExpiresAt.Sub(time.Now()) < min(ttl, poolCrossPodWarmMinRemaining)) {
		if err := r.provider.SetTimeout(cleanupCtx, providerID, min(ttl, poolCrossPodWarmLease)); err != nil {
			return fail("destroy sandbox that failed warm lease extend", err)
		}
	}
	released, victims, ok, err := r.db.RetractAndReleaseSandboxToPool(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, maxIdle)
	if err != nil || !ok {
		r.destroyPoolSandbox(cleanupCtx, sandbox, providerID, "destroy sandbox that failed pool release", "pool_sanitize_failed", err)
		return db.SandboxPoolEntry{}, nil, false, err
	}
	return released, victims, true, nil
}

func (r *Runner) ReleaseSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox) (bool, error) {
	if r == nil || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return false, nil
	}
	providerID := *sandbox.ProviderSandboxID
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(r.cfg.E2B.RequestTimeout*2, 60*time.Second))
	defer cancel()
	_, began, err := r.db.BeginSandboxPoolReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !began {
		return false, err
	}
	maxIdle := max(r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv, r.poolActiveCap())
	released, victims, ok, err := r.sanitizeAndReleaseSandbox(cleanupCtx, sandbox, providerID, r.sandboxTimeout(), maxIdle, true)
	if !ok {
		return err == nil, err
	}
	r.notifyPoolReturned(db.SandboxPoolKey{
		OrganizationUUID: released.OrganizationUUID, WorkspaceUUID: released.WorkspaceUUID,
		EnvironmentUUID: released.EnvironmentUUID, Template: released.Template, NetworkPolicyHash: released.NetworkPolicyHash,
	})
	recordSandboxPauseAction(cleanupCtx, "pool_return")
	for _, victim := range victims {
		r.poolKeys.Delete(victim.ProviderSandboxID)
		killCtx, killCancel := context.WithTimeout(context.WithoutCancel(cleanupCtx), poolKillTimeout)
		if r.provider.Kill(killCtx, victim.ProviderSandboxID) == nil {
			_ = r.db.MarkPoolSandboxDestroyedByProviderID(killCtx, victim.OrganizationUUID, victim.WorkspaceUUID, victim.ProviderSandboxID)
		}
		killCancel()
	}
	return true, nil
}

func (r *Runner) destroyPoolSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID, message, stopReason string, cause error) {
	poolKey, hasPoolKey := r.resolvePoolKeyForSandbox(ctx, sandbox, providerID)
	r.poolKeys.Delete(providerID)
	killCtx, cancel, err := r.drainAndKillProviderSandbox(sandbox, providerID)
	defer cancel()
	r.logger.WarnContext(killCtx, message, "organization_id", sandbox.OrganizationUUID, "workspace_id", sandbox.WorkspaceUUID, "sandbox_id", sandbox.UUID, "error", cause)
	if err == nil && sandbox.UUID != "" {
		_, _ = r.db.TransitionSandboxPhase(killCtx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID, WorkspaceUUID: sandbox.WorkspaceUUID, SandboxUUID: sandbox.UUID,
			NextState: "stopped", NextPhase: db.SandboxPhaseTerminal, StopReason: &stopReason,
		})
	}
	if hasPoolKey {
		r.notifyPoolReturned(poolKey)
	}
}
