package environments

import (
	"context"
	"encoding/json"
	"errors"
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
	counter := sandboxAttributionMetrics.Get().lifetimeMS
	phases := []struct {
		name string
		ms   int64
	}{
		{db.SandboxPhasePreparing, delta.PreparingMS},
		{db.SandboxPhaseToolExecuting, delta.ToolExecutingMS},
		{db.SandboxPhasePortServing, delta.PortServingMS},
		{db.SandboxPhaseIdleRunning, delta.IdleRunningMS},
		{db.SandboxPhasePaused, delta.PausedMS},
		{db.SandboxPhaseStopping, delta.StoppingMS},
	}
	for _, phase := range phases {
		if phase.ms > 0 {
			counter.Add(ctx, phase.ms, metric.WithAttributes(attribute.String("oma.sandbox.phase", phase.name)))
		}
	}
}

func recordPoolAcquisition(ctx context.Context, outcome string) {
	sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String(outcome)))
}

func recordSandboxPauseAction(ctx context.Context, reason string) {
	sandboxAttributionMetrics.Get().pauseActions.Add(ctx, 1, metric.WithAttributes(attribute.String("oma.pause.reason", reason)))
}

type sandboxQuiesceCoordinator struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	locks   map[string]*sync.Mutex
}

func (c *sandboxQuiesceCoordinator) lock(codeSessionUUID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks == nil {
		c.locks = make(map[string]*sync.Mutex)
	}
	mu, ok := c.locks[codeSessionUUID]
	if !ok {
		mu = &sync.Mutex{}
		c.locks[codeSessionUUID] = mu
	}
	return mu
}

func (c *sandboxQuiesceCoordinator) cancel(codeSessionUUID string) {
	c.mu.Lock()
	cancel := c.cancels[codeSessionUUID]
	delete(c.cancels, codeSessionUUID)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *sandboxQuiesceCoordinator) schedule(codeSessionUUID string, parent context.Context) (context.Context, func()) {
	c.mu.Lock()
	if c.cancels == nil {
		c.cancels = make(map[string]context.CancelFunc)
	}
	if prev := c.cancels[codeSessionUUID]; prev != nil {
		prev()
	}
	ctx, cancel := context.WithCancel(parent)
	c.cancels[codeSessionUUID] = cancel
	c.mu.Unlock()
	return ctx, func() {
		cancel()
		c.mu.Lock()
		delete(c.cancels, codeSessionUUID)
		c.mu.Unlock()
	}
}

func canPoolSessionResources(resources []db.SessionResource) bool {
	for _, resource := range resources {
		if resource.ResourceType == sessionresource.GitRepositoryType {
			return false
		}
	}
	return true
}

func sandboxPoolKeyFor(work db.EnvironmentWork, resolution e2bruntime.Resolution) db.SandboxPoolKey {
	return db.SandboxPoolKey{
		OrganizationUUID:  work.OrganizationUUID,
		WorkspaceUUID:     work.WorkspaceUUID,
		EnvironmentUUID:   work.EnvironmentUUID,
		Template:          resolution.Template,
		NetworkPolicyHash: e2bruntime.NetworkPolicyHash(resolution),
	}
}

const (
	poolBaselineFilePath   = "/run/oma-pool-baseline.sha256"
	poolReadonlyPythonPath = "/home/user/.local/share/oma/python"
)

func poolBaselineDigestSnippet() string {
	return "{\n" +
		"  if [ -f /var/lib/dpkg/status ]; then stat -c '%s|%Y|%Z' /var/lib/dpkg/status; fi\n" +
		"  { find /usr/local/bin /opt/env-runner -maxdepth 2 -printf '%p|%y|%s|%T@\\n' 2>/dev/null; find /usr/local/lib /usr/lib/node_modules /usr/lib/python3/dist-packages -maxdepth 1 -printf '%p|%y|%s|%T@\\n' 2>/dev/null; true; } | LC_ALL=C sort\n" +
		"} | sha256sum | cut -d ' ' -f 1"
}

func writePoolBaselineCommand() string {
	return "set -eu\n" +
		"mkdir -p /run\n" +
		"if [ -d " + poolReadonlyPythonPath + " ]; then\n" +
		"  if ! awk '$2 == \"" + poolReadonlyPythonPath + "\" { found=1 } END { exit !found }' /proc/mounts 2>/dev/null; then\n" +
		"    if mount --bind " + poolReadonlyPythonPath + " " + poolReadonlyPythonPath + " 2>/dev/null; then\n" +
		"      mount -o remount,bind,ro " + poolReadonlyPythonPath + " 2>/dev/null || umount " + poolReadonlyPythonPath + " 2>/dev/null || true\n" +
		"    fi\n" +
		"  fi\n" +
		"fi\n" +
		"digest=$(" + poolBaselineDigestSnippet() + ")\n" +
		"printf '%s\\n' \"$digest\" > " + poolBaselineFilePath + ".tmp\n" +
		"mv -f " + poolBaselineFilePath + ".tmp " + poolBaselineFilePath + "\n"
}

func sandboxSanitizeCommand() string {
	return "set -eu\n" +
		"pid1_exe=\"\"\n" +
		"pid1_exe_loaded=0\n" +
		"load_pid1_exe() {\n" +
		"  if [ \"$pid1_exe_loaded\" = \"0\" ]; then\n" +
		"    pid1_exe=$(readlink -f /proc/1/exe 2>/dev/null || true)\n" +
		"    pid1_exe_loaded=1\n" +
		"  fi\n" +
		"}\n" +
		"baseline_pid=\"\"\n" +
		"clean_bg_pid=\"\"\n" +
		"build_keep_pids() {\n" +
		"  keep_pids=\" 1 \"\n" +
		"  cur=$$\n" +
		"  while [ -n \"$cur\" ] && [ \"$cur\" -gt 1 ]; do\n" +
		"    case \"$keep_pids\" in *\" $cur \"*) break ;; esac\n" +
		"    keep_pids=\"$keep_pids$cur \"\n" +
		"    IFS= read -r stat_line < \"/proc/$cur/stat\" 2>/dev/null || break\n" +
		"    rest=${stat_line##*') '}\n" +
		"    set -- $rest\n" +
		"    cur=${2:-0}\n" +
		"  done\n" +
		"}\n" +
		"list_non_self_pids() {\n" +
		"  build_keep_pids\n" +
		"  for d in /proc/[0-9]*; do\n" +
		"    p=${d#/proc/}\n" +
		"    case \"$keep_pids\" in *\" $p \"*) continue ;; esac\n" +
		"    IFS= read -r stat_line < \"$d/stat\" 2>/dev/null || continue\n" +
		"    rest=${stat_line##*') '}\n" +
		"    set -- $rest\n" +
		"    pp=${2:-0}\n" +
		"    if [ \"$pp\" = \"2\" ] || [ \"$p\" = \"2\" ] || [ \"$pp\" = \"$$\" ]; then continue; fi\n" +
		"    if [ -n \"$baseline_pid\" ] && { [ \"$p\" = \"$baseline_pid\" ] || [ \"$pp\" = \"$baseline_pid\" ]; }; then continue; fi\n" +
		"    if [ -n \"$clean_bg_pid\" ] && { [ \"$p\" = \"$clean_bg_pid\" ] || [ \"$pp\" = \"$clean_bg_pid\" ]; }; then continue; fi\n" +
		"    printf '%s\\n' \"$p\"\n" +
		"  done\n" +
		"}\n" +
		"wait_pids_gone() {\n" +
		"  pids=\"$1\"\n" +
		"  tries=\"$2\"\n" +
		"  spin=0\n" +
		"  while [ \"$spin\" -lt 15 ]; do\n" +
		"    spin=$((spin+1))\n" +
		"    alive=\"\"\n" +
		"    for p in $pids; do\n" +
		"      if [ -d \"/proc/$p\" ]; then\n" +
		"        alive=\"$alive $p\"\n" +
		"      fi\n" +
		"    done\n" +
		"    [ -n \"$alive\" ] || return 0\n" +
		"    pids=\"$alive\"\n" +
		"  done\n" +
		"  i=0\n" +
		"  while [ \"$i\" -lt \"$tries\" ]; do\n" +
		"    i=$((i+1))\n" +
		"    if [ \"$i\" -le 25 ]; then\n" +
		"      sleep 0.002\n" +
		"    else\n" +
		"      sleep 0.01\n" +
		"    fi\n" +
		"    alive=\"\"\n" +
		"    for p in $pids; do\n" +
		"      if [ -d \"/proc/$p\" ]; then\n" +
		"        alive=\"$alive $p\"\n" +
		"      fi\n" +
		"    done\n" +
		"    [ -n \"$alive\" ] || return 0\n" +
		"    pids=\"$alive\"\n" +
		"  done\n" +
		"  return 1\n" +
		"}\n" +
		"non_self_pids=$(list_non_self_pids)\n" +
		"cached_em_pids=\"\"\n" +
		"cached_rclone_pids=\"\"\n" +
		"cached_stray_pids=\"\"\n" +
		"for pid in $non_self_pids; do\n" +
		"  [ -e \"/proc/$pid\" ] || continue\n" +
		"  exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || true)\n" +
		"  if [ -z \"$exe\" ]; then\n" +
		"    exe=$(tr '\\0' ' ' < \"/proc/$pid/cmdline\" 2>/dev/null | awk '{print $1}' || true)\n" +
		"  fi\n" +
		"  case \"$exe\" in\n" +
		"    */environment-manager*) cached_em_pids=\"$cached_em_pids $pid\" ;;\n" +
		"    /opt/rclone/rclone-filestore*) cached_rclone_pids=\"$cached_rclone_pids $pid\" ;;\n" +
		"    /usr/local/bin/envd*) ;;\n" +
		"    *)\n" +
		"      load_pid1_exe\n" +
		"      if [ -n \"$pid1_exe\" ] && [ \"$exe\" = \"$pid1_exe\" ]; then continue; fi\n" +
		"      cached_stray_pids=\"$cached_stray_pids $pid\"\n" +
		"      ;;\n" +
		"  esac\n" +
		"done\n" +
		"list_pids_by_exe() {\n" +
		"  pattern=\"$1\"\n" +
		"  case \"$pattern\" in\n" +
		"    '*/environment-manager*') printf '%s' \"$cached_em_pids\"; return 0 ;;\n" +
		"    '/opt/rclone/rclone-filestore*') printf '%s' \"$cached_rclone_pids\"; return 0 ;;\n" +
		"  esac\n" +
		"  for pid in $non_self_pids; do\n" +
		"    [ -e \"/proc/$pid\" ] || continue\n" +
		"    exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || true)\n" +
		"    if [ -z \"$exe\" ]; then\n" +
		"      exe=$(tr '\\0' ' ' < \"/proc/$pid/cmdline\" 2>/dev/null | awk '{print $1}' || true)\n" +
		"    fi\n" +
		"    case \"$exe\" in $pattern) printf '%s\\n' \"$pid\" ;; esac\n" +
		"  done\n" +
		"}\n" +
		"stop_pids_by_exe() {\n" +
		"  pattern=\"$1\"\n" +
		"  allow_kill=\"$2\"\n" +
		"  tries=\"$3\"\n" +
		"  pids=$(list_pids_by_exe \"$pattern\")\n" +
		"  [ -n \"$pids\" ] || return 0\n" +
		"  kill -TERM $pids 2>/dev/null || true\n" +
		"  if wait_pids_gone \"$pids\" \"$tries\"; then return 0; fi\n" +
		"  if [ \"$allow_kill\" = \"1\" ]; then\n" +
		"    kill -KILL $pids 2>/dev/null || true\n" +
		"    if wait_pids_gone \"$pids\" 100; then return 0; fi\n" +
		"  fi\n" +
		"  return 1\n" +
		"}\n" +
		"if [ -f " + poolBaselineFilePath + " ]; then\n" +
		"  ( expected=$(cat " + poolBaselineFilePath + "); actual=$(" + poolBaselineDigestSnippet() + "); [ \"$actual\" = \"$expected\" ] ) &\n" +
		"  baseline_pid=$!\n" +
		"fi\n" +
		"stop_pids_by_exe '*/environment-manager*' 1 0 || exit 11\n" +
		"list_stray_pids() {\n" +
		"  if [ \"${1:-}\" = \"cached\" ]; then\n" +
		"    printf '%s' \"$cached_stray_pids\"\n" +
		"    return 0\n" +
		"  fi\n" +
		"  load_pid1_exe\n" +
		"  for pid in $(list_non_self_pids); do\n" +
		"    [ -e \"/proc/$pid\" ] || continue\n" +
		"    exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || true)\n" +
		"    if [ -n \"$pid1_exe\" ] && [ \"$exe\" = \"$pid1_exe\" ]; then continue; fi\n" +
		"    case \"$exe\" in /opt/rclone/rclone-filestore*|/usr/local/bin/envd*) continue ;; esac\n" +
		"    printf '%s\\n' \"$pid\"\n" +
		"  done\n" +
		"}\n" +
		"stray=$(list_stray_pids cached)\n" +
		"if [ -n \"$stray\" ]; then\n" +
		"  kill -TERM $stray 2>/dev/null || true\n" +
		"  if ! wait_pids_gone \"$stray\" 1; then\n" +
		"    kill -KILL $stray 2>/dev/null || true\n" +
		"    wait_pids_gone \"$stray\" 50 || true\n" +
		"  fi\n" +
		"  if [ -n \"$(list_stray_pids)\" ]; then exit 12; fi\n" +
		"fi\n" +
		"(\n" +
		"  py_ro=0\n" +
		"  if [ -d " + poolReadonlyPythonPath + " ]; then\n" +
		"    while read -r _ mp _ opts _; do\n" +
		"      if [ \"$mp\" = \"" + poolReadonlyPythonPath + "\" ]; then\n" +
		"        case \",$opts,\" in *,ro,*) py_ro=1; break ;; esac\n" +
		"      fi\n" +
		"    done < /proc/mounts\n" +
		"  fi\n" +
		"  if [ \"$py_ro\" != \"1\" ]; then\n" +
		"    if [ -d " + poolReadonlyPythonPath + " ]; then\n" +
		"      find " + poolReadonlyPythonPath + " -mindepth 4 -maxdepth 4 -print0 2>/dev/null | xargs -0 -r -P 4 rm -rf -- 2>/dev/null || true\n" +
		"    fi\n" +
		"    if [ -d /home/user/.local ]; then\n" +
		"      rm -rf /home/user/.local\n" +
		"    fi\n" +
		"  fi\n" +
		"  set --\n" +
		"  for item in /root/.claude/MEMORY.md /root/.cache /root/.npm /root/.pip /root/.local /root/.cargo /root/.gem /root/go; do\n" +
		"    if [ -e \"$item\" ] || [ -L \"$item\" ]; then set -- \"$@\" \"$item\"; fi\n" +
		"  done\n" +
		"  for item in /tmp/* /tmp/.[!.]* /tmp/..?*; do\n" +
		"    [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"    name=${item##*/}\n" +
		"    if [ \"$name\" = \"rclone-mounts\" ] || [ \"$name\" = \"rclone-mount-config.json\" ]; then continue; fi\n" +
		"    set -- \"$@\" \"$item\"\n" +
		"  done\n" +
		"  if [ \"$py_ro\" = \"1\" ]; then\n" +
		"    for item in /home/user/.local/* /home/user/.local/.[!.]* /home/user/.local/..?*; do\n" +
		"      [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"      if [ \"${item##*/}\" = \"share\" ]; then continue; fi\n" +
		"      set -- \"$@\" \"$item\"\n" +
		"    done\n" +
		"    for item in /home/user/.local/share/* /home/user/.local/share/.[!.]* /home/user/.local/share/..?*; do\n" +
		"      [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"      if [ \"${item##*/}\" = \"oma\" ]; then continue; fi\n" +
		"      set -- \"$@\" \"$item\"\n" +
		"    done\n" +
		"    for item in /home/user/.local/share/oma/* /home/user/.local/share/oma/.[!.]* /home/user/.local/share/oma/..?*; do\n" +
		"      [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"      if [ \"${item##*/}\" = \"python\" ]; then continue; fi\n" +
		"      set -- \"$@\" \"$item\"\n" +
		"    done\n" +
		"  fi\n" +
		"  for item in /home/user/* /home/user/.[!.]* /home/user/..?*; do\n" +
		"    [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"    if [ \"${item##*/}\" = \".local\" ]; then continue; fi\n" +
		"    set -- \"$@\" \"$item\"\n" +
		"  done\n" +
		"  for item in /var/tmp/* /var/tmp/.[!.]* /var/tmp/..?* /dev/shm/* /dev/shm/.[!.]* /dev/shm/..?* /root/.claude/skills/* /root/.claude/skills/.[!.]* /root/.claude/skills/..?*; do\n" +
		"    [ -e \"$item\" ] || [ -L \"$item\" ] || continue\n" +
		"    set -- \"$@\" \"$item\"\n" +
		"  done\n" +
		"  [ \"$#\" -eq 0 ] || rm -rf -- \"$@\"\n" +
		") &\n" +
		"clean_bg_pid=$!\n" +
		"sync_writable_mounts() {\n" +
		"  while read -r _ mp fstype opts _; do\n" +
		"    case \"$fstype\" in\n" +
		"      fuse.rclone*)\n" +
		"        case \",$opts,\" in\n" +
		"          *,ro,*) ;;\n" +
		"          *) sync -f \"$mp\" ;;\n" +
		"        esac\n" +
		"        ;;\n" +
		"    esac\n" +
		"  done < /proc/mounts\n" +
		"}\n" +
		"sync_writable_mounts\n" +
		"unmount_once() {\n" +
		"  target=\"$1\"\n" +
		"  umount \"$target\" 2>/dev/null && return 0\n" +
		"  fusermount3 -u \"$target\" 2>/dev/null && return 0\n" +
		"  fusermount -u \"$target\" 2>/dev/null\n" +
		"}\n" +
		"unmount_strict() {\n" +
		"  target=\"$1\"\n" +
		"  u=0\n" +
		"  while [ \"$u\" -lt 200 ]; do\n" +
		"    u=$((u+1))\n" +
		"    if unmount_once \"$target\"; then\n" +
		"      return 0\n" +
		"    fi\n" +
		"    if ! mountpoint -q \"$target\" 2>/dev/null; then\n" +
		"      return 0\n" +
		"    fi\n" +
		"    if [ \"$u\" -le 100 ]; then\n" +
		"      sleep 0.002\n" +
		"    else\n" +
		"      sleep 0.01\n" +
		"    fi\n" +
		"  done\n" +
		"  printf 'unmount_strict failed: %s\\n' \"$target\" >&2\n" +
		"  return 1\n" +
		"}\n" +
		"has_rclone_mount() {\n" +
		"  while read -r _ _ fstype _; do\n" +
		"    case \"$fstype\" in fuse.rclone*) return 0 ;; esac\n" +
		"  done < /proc/mounts\n" +
		"  return 1\n" +
		"}\n" +
		"set --\n" +
		"while read -r _ mp fstype _; do\n" +
		"  case \"$fstype\" in\n" +
		"    fuse.rclone*) set -- \"$@\" \"$mp\" ;;\n" +
		"  esac\n" +
		"done < /proc/mounts\n" +
		"if [ \"$#\" -gt 0 ]; then\n" +
		"  if ! umount \"$@\" 2>/dev/null; then\n" +
		"    unmount_pids=\"\"\n" +
		"    while read -r _ mp fstype _; do\n" +
		"      case \"$fstype\" in\n" +
		"        fuse.rclone*)\n" +
		"          unmount_strict \"$mp\" &\n" +
		"          unmount_pids=\"$unmount_pids $!\"\n" +
		"          ;;\n" +
		"      esac\n" +
		"    done < /proc/mounts\n" +
		"    for upid in $unmount_pids; do\n" +
		"      wait \"$upid\" || exit 13\n" +
		"    done\n" +
		"  fi\n" +
		"fi\n" +
		"if has_rclone_mount; then\n" +
		"  while read -r _ mp fstype _; do\n" +
		"    case \"$fstype\" in fuse.rclone*) unmount_strict \"$mp\" || exit 14 ;; esac\n" +
		"  done < /proc/mounts\n" +
		"  if has_rclone_mount; then exit 16; fi\n" +
		"fi\n" +
		"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 1 0 || exit 15\n" +
		"rm -rf /tmp/rclone-mounts /tmp/rclone-mount-config.json &\n" +
		"rm_rclone_pid=$!\n" +
		"wait \"$rm_rclone_pid\" \"$clean_bg_pid\"\n" +
		"[ -d /home/user ] && [ -d /tmp ] && [ -d /var/tmp ] && [ -d /dev/shm ] && [ -d /root/.claude/skills ] || mkdir -p /home/user /tmp /var/tmp /dev/shm /root/.claude/skills\n" +
		"if [ -n \"$baseline_pid\" ]; then\n" +
		"  wait \"$baseline_pid\" || exit 17\n" +
		"fi\n"
}

const (
	poolDefaultConcurrentCreates = 2
	poolDefaultActiveCap         = 10
	poolAdaptiveMaxCapMultiplier = 4
	poolAdaptiveMaxCapFloor      = 40
	poolAdaptiveRatio            = 10
	poolWaitBaseInterval         = 250 * time.Millisecond
	poolWaitMaxInterval          = 1500 * time.Millisecond
	poolFollowerWaitInterval     = 2 * time.Second
	poolLiveCacheTTL             = 500 * time.Millisecond
	poolPendingCacheTTL          = 200 * time.Millisecond
	poolStealMissCooldown        = 500 * time.Millisecond
	poolCreateFailureBackoff     = 2 * time.Second
	poolCrossPodWarmLease        = 10 * time.Second
	poolCrossPodWarmMinRemaining = 5 * time.Second
	poolKillTimeout              = 30 * time.Second
)

var (
	pauseRetryDelays       = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	errPoolHandoffRejected = errors.New("pool handoff rejected")
)

type sandboxPoolHandoff struct {
	oldSandbox        db.EnvironmentSandbox
	providerSandboxID string
	reply             chan error
}

type poolCountCacheEntry struct {
	count     int
	expiresAt time.Time
}

type SandboxPoolCoordinator struct {
	mu              sync.Mutex
	waiters         map[db.SandboxPoolKey][]chan struct{}
	handoffs        map[db.SandboxPoolKey][]chan sandboxPoolHandoff
	handoffInFlight map[db.SandboxPoolKey]int
	polling         map[db.SandboxPoolKey]bool
	pollCooldown    map[db.SandboxPoolKey]time.Time
	creating        map[db.SandboxPoolKey]int
	liveCache       map[db.SandboxPoolKey]poolCountCacheEntry
	pendingCache    map[db.SandboxPoolKey]poolCountCacheEntry
	stealCooldown   map[db.SandboxPoolKey]time.Time
	createBackoff   map[db.SandboxPoolKey]time.Time
}

func (c *SandboxPoolCoordinator) tryBeginPoll(key db.SandboxPoolKey) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.polling == nil {
		c.polling = make(map[db.SandboxPoolKey]bool)
	}
	if c.polling[key] {
		return false, poolFollowerWaitInterval
	}
	if until := c.pollCooldown[key]; !until.IsZero() {
		if remaining := time.Until(until); remaining > 0 {
			return false, remaining
		}
	}
	c.polling[key] = true
	return true, 0
}

func (c *SandboxPoolCoordinator) endPoll(key db.SandboxPoolKey, wakeNext bool, cooldown time.Duration) {
	c.mu.Lock()
	delete(c.polling, key)
	if cooldown > 0 {
		if c.pollCooldown == nil {
			c.pollCooldown = make(map[db.SandboxPoolKey]time.Time)
		}
		c.pollCooldown[key] = time.Now().Add(cooldown)
	} else {
		delete(c.pollCooldown, key)
	}
	var head chan struct{}
	if wakeNext {
		queue := c.waiters[key]
		if len(queue) > 0 {
			head = queue[0]
			if len(queue) == 1 {
				delete(c.waiters, key)
			} else {
				c.waiters[key] = queue[1:]
			}
		}
	}
	c.mu.Unlock()
	if head != nil {
		close(head)
	}
}

func (c *SandboxPoolCoordinator) waiterCount(key db.SandboxPoolKey) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters[key])
}

func (c *SandboxPoolCoordinator) canAttemptSteal(key db.SandboxPoolKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until := c.stealCooldown[key]
	return until.IsZero() || !time.Now().Before(until)
}

func (c *SandboxPoolCoordinator) recordStealMiss(key db.SandboxPoolKey) {
	c.mu.Lock()
	if c.stealCooldown == nil {
		c.stealCooldown = make(map[db.SandboxPoolKey]time.Time)
	}
	c.stealCooldown[key] = time.Now().Add(poolStealMissCooldown)
	c.mu.Unlock()
}

func (c *SandboxPoolCoordinator) HasWaiters(key db.SandboxPoolKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters[key]) > 0 || len(c.handoffs[key]) > 0
}

func (c *SandboxPoolCoordinator) InvalidateLiveCache(key db.SandboxPoolKey) {
	c.mu.Lock()
	delete(c.liveCache, key)
	c.mu.Unlock()
}

func (c *SandboxPoolCoordinator) RecordCreateFailure(key db.SandboxPoolKey, backoff time.Duration) {
	if backoff <= 0 {
		return
	}
	c.mu.Lock()
	if c.createBackoff == nil {
		c.createBackoff = make(map[db.SandboxPoolKey]time.Time)
	}
	c.createBackoff[key] = time.Now().Add(backoff)
	delete(c.liveCache, key)
	c.mu.Unlock()
}

func (c *SandboxPoolCoordinator) createBackoffRemaining(key db.SandboxPoolKey) time.Duration {
	c.mu.Lock()
	until := c.createBackoff[key]
	c.mu.Unlock()
	if until.IsZero() {
		return 0
	}
	return max(time.Until(until), 0)
}

func (c *SandboxPoolCoordinator) cachedCountLive(key db.SandboxPoolKey, countLive func() (int, error)) (int, error) {
	if countLive == nil {
		return 0, nil
	}
	now := time.Now()
	c.mu.Lock()
	if entry, ok := c.liveCache[key]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.count, nil
	}
	c.mu.Unlock()
	count, err := countLive()
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	if c.liveCache == nil {
		c.liveCache = make(map[db.SandboxPoolKey]poolCountCacheEntry)
	}
	c.liveCache[key] = poolCountCacheEntry{count: count, expiresAt: time.Now().Add(poolLiveCacheTTL)}
	c.mu.Unlock()
	return count, nil
}

func (c *SandboxPoolCoordinator) cachedHasPending(key db.SandboxPoolKey, countPending func() (int, error)) bool {
	if countPending == nil {
		return false
	}
	now := time.Now()
	c.mu.Lock()
	if entry, ok := c.pendingCache[key]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.count > 0
	}
	c.mu.Unlock()
	count, err := countPending()
	if err != nil {
		return false
	}
	if count > 0 {
		c.mu.Lock()
		if c.pendingCache == nil {
			c.pendingCache = make(map[db.SandboxPoolKey]poolCountCacheEntry)
		}
		c.pendingCache[key] = poolCountCacheEntry{count: count, expiresAt: time.Now().Add(poolPendingCacheTTL)}
		c.mu.Unlock()
		return true
	}
	return false
}

func (c *SandboxPoolCoordinator) TryClaimHandoffSlot(key db.SandboxPoolKey) (func(), bool) {
	c.mu.Lock()
	if len(c.handoffs[key]) <= c.handoffInFlight[key] {
		c.mu.Unlock()
		return nil, false
	}
	if c.handoffInFlight == nil {
		c.handoffInFlight = make(map[db.SandboxPoolKey]int)
	}
	c.handoffInFlight[key]++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.handoffInFlight[key] > 0 {
				c.handoffInFlight[key]--
				if c.handoffInFlight[key] == 0 {
					delete(c.handoffInFlight, key)
				}
			}
			c.mu.Unlock()
		})
	}, true
}

func (c *SandboxPoolCoordinator) enqueueWaiter(key db.SandboxPoolKey) (chan struct{}, chan sandboxPoolHandoff) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waiters == nil {
		c.waiters = make(map[db.SandboxPoolKey][]chan struct{})
	}
	if c.handoffs == nil {
		c.handoffs = make(map[db.SandboxPoolKey][]chan sandboxPoolHandoff)
	}
	ch := make(chan struct{})
	handoffCh := make(chan sandboxPoolHandoff, 1)
	c.waiters[key] = append(c.waiters[key], ch)
	c.handoffs[key] = append(c.handoffs[key], handoffCh)
	return ch, handoffCh
}

func (c *SandboxPoolCoordinator) removeWaiter(key db.SandboxPoolKey, target chan struct{}, handoffTarget chan sandboxPoolHandoff) {
	c.mu.Lock()
	defer c.mu.Unlock()
	queue := c.waiters[key]
	for i, ch := range queue {
		if ch == target {
			c.waiters[key] = append(queue[:i], queue[i+1:]...)
			if len(c.waiters[key]) == 0 {
				delete(c.waiters, key)
			}
			break
		}
	}
	hQueue := c.handoffs[key]
	for i, ch := range hQueue {
		if ch == handoffTarget {
			c.handoffs[key] = append(hQueue[:i], hQueue[i+1:]...)
			if len(c.handoffs[key]) == 0 {
				delete(c.handoffs, key)
			}
			break
		}
	}
}

func (c *SandboxPoolCoordinator) TryDeliverHandoff(key db.SandboxPoolKey, handoff sandboxPoolHandoff) bool {
	c.mu.Lock()
	queue := c.handoffs[key]
	var head chan sandboxPoolHandoff
	if len(queue) > 0 {
		head = queue[0]
		if len(queue) == 1 {
			delete(c.handoffs, key)
		} else {
			c.handoffs[key] = queue[1:]
		}
	}
	c.mu.Unlock()
	if head == nil {
		return false
	}
	head <- handoff
	return true
}

func (c *SandboxPoolCoordinator) NotifyReturned(key db.SandboxPoolKey) {
	c.mu.Lock()
	delete(c.liveCache, key)
	delete(c.pollCooldown, key)
	delete(c.stealCooldown, key)
	queue := c.waiters[key]
	var head chan struct{}
	if len(queue) > 0 {
		head = queue[0]
		if len(queue) == 1 {
			delete(c.waiters, key)
		} else {
			c.waiters[key] = queue[1:]
		}
	}
	c.mu.Unlock()
	if head != nil {
		close(head)
	}
}

func (c *SandboxPoolCoordinator) TryBeginCreate(key db.SandboxPoolKey) (func(), bool) {
	return c.TryBeginCreateWithLimit(key, 1)
}

func (c *SandboxPoolCoordinator) TryBeginCreateWithLimit(key db.SandboxPoolKey, limit int) (func(), bool) {
	if limit <= 0 {
		limit = 1
	}
	c.mu.Lock()
	if c.creating == nil {
		c.creating = make(map[db.SandboxPoolKey]int)
	}
	if c.creating[key] >= limit {
		c.mu.Unlock()
		return nil, false
	}
	c.creating[key]++
	delete(c.liveCache, key)
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.creating[key] > 0 {
				c.creating[key]--
			}
			delete(c.liveCache, key)
			c.mu.Unlock()
			c.NotifyReturned(key)
		})
	}, true
}

func (c *SandboxPoolCoordinator) currentCreating(key db.SandboxPoolKey) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creating[key]
}

func (c *SandboxPoolCoordinator) WaitForReturn(ctx context.Context, key db.SandboxPoolKey, maxWait time.Duration) bool {
	_, _, woke := c.waitForReturnOrHandoff(ctx, key, maxWait)
	return woke
}

func (c *SandboxPoolCoordinator) waitForReturnOrHandoff(ctx context.Context, key db.SandboxPoolKey, maxWait time.Duration) (sandboxPoolHandoff, bool, bool) {
	if maxWait <= 0 {
		return sandboxPoolHandoff{}, false, false
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	ch, handoffCh := c.enqueueWaiter(key)
	select {
	case handoff := <-handoffCh:
		c.removeWaiter(key, ch, handoffCh)
		return handoff, true, true
	case <-ctx.Done():
		c.removeWaiter(key, ch, handoffCh)
		select {
		case handoff := <-handoffCh:
			handoff.reply <- ctx.Err()
		default:
		}
		return sandboxPoolHandoff{}, false, false
	case <-ch:
		c.removeWaiter(key, ch, handoffCh)
		select {
		case handoff := <-handoffCh:
			return handoff, true, true
		default:
		}
		return sandboxPoolHandoff{}, false, true
	case <-timer.C:
		c.removeWaiter(key, ch, handoffCh)
		select {
		case handoff := <-handoffCh:
			return handoff, true, true
		default:
		}
		return sandboxPoolHandoff{}, false, false
	}
}

func (c *SandboxPoolCoordinator) AcquireOrClaimCreate(
	ctx context.Context,
	key db.SandboxPoolKey,
	softCap int,
	countLive func() (int, error),
	tryAcquire func() (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), error) {
	return c.acquireOrClaimCreateWithPool(ctx, key, softCap, softCap, 1, countLive, tryAcquire, nil, nil)
}

func (c *SandboxPoolCoordinator) effectiveActiveCap(key db.SandboxPoolKey, baseCap, maxCap, live int) int {
	if maxCap <= baseCap {
		return baseCap
	}
	demand := live + c.waiterCount(key) + 1
	target := (demand + poolAdaptiveRatio - 1) / poolAdaptiveRatio
	return min(max(target, baseCap), maxCap)
}

func (c *SandboxPoolCoordinator) pollPoolAsLeader(
	key db.SandboxPoolKey,
	baseCap int,
	maxCap int,
	maxConcurrentCreates int,
	countLive func() (int, error),
	tryAcquire func() (db.SandboxPoolEntry, bool, error),
	trySteal func() (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), time.Duration, error) {
	entry, hit, err := tryAcquire()
	if err != nil || hit {
		return entry, hit, nil, 0, err
	}
	creating := c.currentCreating(key)
	dbLive, countErr := c.cachedCountLive(key, countLive)
	if countErr != nil {
		return db.SandboxPoolEntry{}, false, nil, 0, countErr
	}
	live := creating + dbLive
	activeCap := c.effectiveActiveCap(key, baseCap, maxCap, live)
	backoff := c.createBackoffRemaining(key)
	if live < activeCap && backoff == 0 {
		createLimit := min(maxConcurrentCreates, activeCap-dbLive)
		if endCreate, ok := c.TryBeginCreateWithLimit(key, createLimit); ok {
			return db.SandboxPoolEntry{}, false, endCreate, 0, nil
		}
	}
	if trySteal != nil && c.canAttemptSteal(key) {
		stolen, ok, stealErr := trySteal()
		if stealErr != nil || ok {
			return stolen, ok, nil, 0, stealErr
		}
		c.recordStealMiss(key)
	}
	return db.SandboxPoolEntry{}, false, nil, backoff, nil
}

func (c *SandboxPoolCoordinator) acquireOrClaimCreateWithPool(
	ctx context.Context,
	key db.SandboxPoolKey,
	baseCap int,
	maxCap int,
	maxConcurrentCreates int,
	countLive func() (int, error),
	tryAcquire func() (db.SandboxPoolEntry, bool, error),
	trySteal func() (db.SandboxPoolEntry, bool, error),
	acceptHandoff func(sandboxPoolHandoff) (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), error) {
	if baseCap <= 0 {
		baseCap = poolDefaultActiveCap
	}
	if maxCap < baseCap {
		maxCap = baseCap
	}
	if maxConcurrentCreates <= 0 {
		maxConcurrentCreates = 1
	}
	waitInterval := poolWaitBaseInterval
	for {
		sleepDuration := poolFollowerWaitInterval
		if isLeader, cooldownRemaining := c.tryBeginPoll(key); isLeader {
			entry, hit, endCreate, backoff, err := c.pollPoolAsLeader(
				key,
				baseCap,
				maxCap,
				maxConcurrentCreates,
				countLive,
				tryAcquire,
				trySteal,
			)
			if err != nil || hit || endCreate != nil {
				c.endPoll(key, true, 0)
				return entry, hit, endCreate, err
			}
			sleepDuration = waitInterval
			if backoff > 0 && backoff < sleepDuration {
				sleepDuration = backoff
			}
			c.endPoll(key, false, sleepDuration)
		} else if cooldownRemaining > 0 {
			sleepDuration = max(cooldownRemaining, poolWaitBaseInterval)
		}
		handoff, gotHandoff, woke := c.waitForReturnOrHandoff(ctx, key, sleepDuration)
		if gotHandoff {
			waitInterval = poolWaitBaseInterval
			if acceptHandoff == nil {
				handoff.reply <- errors.New("pool handoff unsupported")
				continue
			}
			accepted, ok, acceptErr := acceptHandoff(handoff)
			if acceptErr == nil && ok {
				return accepted, true, nil, nil
			}
			continue
		}
		if woke {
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

func (r *Runner) poolActiveCapBounds() (int, int) {
	if r.cfg.SandboxLifecycle.PoolMaxActivePerEnv > 0 {
		capVal := r.cfg.SandboxLifecycle.PoolMaxActivePerEnv
		return capVal, capVal
	}
	baseCap := poolDefaultActiveCap
	if r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv > 0 {
		baseCap = max(r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv*5, poolDefaultActiveCap)
	}
	maxCap := max(baseCap*poolAdaptiveMaxCapMultiplier, poolAdaptiveMaxCapFloor)
	return baseCap, maxCap
}

func (r *Runner) poolConcurrentCreateLimit() int {
	if r.cfg.SandboxLifecycle.PoolMaxConcurrentCreates > 0 {
		return r.cfg.SandboxLifecycle.PoolMaxConcurrentCreates
	}
	return poolDefaultConcurrentCreates
}

func (r *Runner) poolCommandTimeout() time.Duration {
	return max(r.cfg.E2B.RequestTimeout, 30*time.Second)
}

func (r *Runner) poolCleanupTimeout() time.Duration {
	return max(r.cfg.E2B.RequestTimeout*2, 60*time.Second)
}

func (r *Runner) poolKeyForSandbox(providerID string) (db.SandboxPoolKey, bool) {
	if providerID == "" {
		return db.SandboxPoolKey{}, false
	}
	raw, ok := r.poolKeys.Load(providerID)
	if !ok {
		return db.SandboxPoolKey{}, false
	}
	key, ok := raw.(db.SandboxPoolKey)
	return key, ok
}

func (r *Runner) resolvePoolKeyForSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (db.SandboxPoolKey, bool) {
	if key, ok := r.poolKeyForSandbox(providerID); ok {
		return key, true
	}
	if r == nil || r.db == nil || sandbox.PoolEntryUUID == nil || *sandbox.PoolEntryUUID == "" {
		return db.SandboxPoolKey{}, false
	}
	key, found, err := r.db.GetSandboxPoolKeyByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, *sandbox.PoolEntryUUID)
	if err != nil || !found {
		return db.SandboxPoolKey{}, false
	}
	if providerID != "" {
		r.poolKeys.Store(providerID, key)
	}
	return key, true
}

type provisionedSandboxResult struct {
	providerSandboxID   string
	reusedFromPool      bool
	deferredLeaseExtend bool
}

const poolFreshReleaseParallelWindow = 8 * time.Second

func (r *Runner) provisionOrAcquireProviderSandbox(
	ctx context.Context,
	record *db.EnvironmentSandbox,
	env db.Environment,
	work *db.EnvironmentWork,
	resolution e2bruntime.Resolution,
	poolable bool,
) (provisionedSandboxResult, error) {
	poolKey := sandboxPoolKeyFor(*work, resolution)
	providerSandboxID, poolEntryUUID, reusedFromPool, deferredLeaseExtend, endCreate, err := r.acquirePooledSandbox(ctx, *record, *work, resolution, poolable)
	if err != nil {
		return provisionedSandboxResult{}, err
	}
	if reusedFromPool {
		record.PoolEntryUUID = &poolEntryUUID
		r.poolKeys.Store(providerSandboxID, poolKey)
		return provisionedSandboxResult{
			providerSandboxID:   providerSandboxID,
			reusedFromPool:      true,
			deferredLeaseExtend: deferredLeaseExtend,
		}, nil
	}
	_ = r.db.MarkSandboxPreparingStarted(ctx, record.OrganizationUUID, record.WorkspaceUUID, record.UUID)
	sandbox, createErr := r.provider.Create(ctx, env, work, resolution)
	if createErr != nil {
		if endCreate != nil {
			r.poolNotifier.RecordCreateFailure(poolKey, poolCreateFailureBackoff)
			endCreate()
		}
		return provisionedSandboxResult{}, createErr
	}
	providerSandboxID = sandbox.ID
	if endCreate != nil {
		r.registerNewPoolSandbox(ctx, record, poolKey, providerSandboxID, endCreate)
	}
	return provisionedSandboxResult{providerSandboxID: providerSandboxID}, nil
}

func (r *Runner) registerNewPoolSandbox(
	ctx context.Context,
	record *db.EnvironmentSandbox,
	poolKey db.SandboxPoolKey,
	providerSandboxID string,
	endCreate func(),
) {
	defer endCreate()
	if providerSandboxID == "" {
		return
	}
	entry, err := r.db.RegisterLeasedPoolSandbox(ctx, poolKey, providerSandboxID, record.UUID)
	if err == nil {
		record.PoolEntryUUID = &entry.UUID
		r.poolKeys.Store(providerSandboxID, poolKey)
	}
	recordPoolAcquisition(ctx, "created")
}

func (r *Runner) recordPoolBaselineIfNeeded(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID string, reusedFromPool bool) error {
	if reusedFromPool || record.PoolEntryUUID == nil || *record.PoolEntryUUID == "" || providerSandboxID == "" {
		return nil
	}
	return r.runSandboxCommand(ctx, providerSandboxID, writePoolBaselineCommand(), r.poolCommandTimeout())
}

func (r *Runner) acquirePooledSandbox(
	ctx context.Context,
	record db.EnvironmentSandbox,
	work db.EnvironmentWork,
	resolution e2bruntime.Resolution,
	poolable bool,
) (string, string, bool, bool, func(), error) {
	if !poolable || !r.cfg.SandboxLifecycle.PoolEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return "", "", false, false, nil, nil
	}
	key := sandboxPoolKeyFor(work, resolution)
	ttl := r.sandboxTimeout()
	deferredLeaseExtend := false
	countLive := func() (int, error) {
		count, err := r.db.CountLivePooledSandboxesForKey(ctx, key)
		return int(count), err
	}
	tryAcquire := func() (db.SandboxPoolEntry, bool, error) {
		for range 4 {
			candidate, ok, acquireErr := r.db.AcquirePooledSandbox(ctx, key, record.UUID)
			if acquireErr != nil || !ok {
				return db.SandboxPoolEntry{}, false, acquireErr
			}
			if candidate.LastReleasedAt != nil && time.Since(*candidate.LastReleasedAt) < poolFreshReleaseParallelWindow {
				deferredLeaseExtend = true
				return candidate, true, nil
			}
			if setErr := r.provider.SetTimeout(ctx, candidate.ProviderSandboxID, ttl); setErr != nil {
				if errors.Is(setErr, sandboxruntime.ErrSandboxNotFound) {
					_ = r.db.MarkPoolSandboxDestroyed(ctx, candidate.OrganizationUUID, candidate.WorkspaceUUID, candidate.UUID)
					continue
				}
				_ = r.db.MarkPoolSandboxDraining(ctx, candidate.OrganizationUUID, candidate.WorkspaceUUID, candidate.ProviderSandboxID)
				return db.SandboxPoolEntry{}, false, setErr
			}
			return candidate, true, nil
		}
		return db.SandboxPoolEntry{}, false, nil
	}
	trySteal := func() (db.SandboxPoolEntry, bool, error) {
		return r.stealPausedSandboxForPool(ctx, key, record, ttl)
	}
	acceptHandoff := func(handoff sandboxPoolHandoff) (db.SandboxPoolEntry, bool, error) {
		entry, _, transferred, transferErr := r.db.TransferPooledSandboxLease(
			ctx,
			handoff.oldSandbox.OrganizationUUID,
			handoff.oldSandbox.WorkspaceUUID,
			handoff.oldSandbox.UUID,
			record.UUID,
		)
		if transferErr != nil || !transferred {
			if transferErr == nil {
				transferErr = errPoolHandoffRejected
			}
			handoff.reply <- transferErr
			return db.SandboxPoolEntry{}, false, transferErr
		}
		handoff.reply <- nil
		return entry, true, nil
	}
	baseCap, maxCap := r.poolActiveCapBounds()
	entry, hit, endCreate, err := r.poolNotifier.acquireOrClaimCreateWithPool(
		ctx,
		key,
		baseCap,
		maxCap,
		r.poolConcurrentCreateLimit(),
		countLive,
		tryAcquire,
		trySteal,
		acceptHandoff,
	)
	if err != nil {
		return "", "", false, false, nil, err
	}
	if hit {
		recordPoolAcquisition(ctx, "reused")
		return entry.ProviderSandboxID, entry.UUID, true, deferredLeaseExtend, nil, nil
	}
	return "", "", false, false, endCreate, nil
}

func (r *Runner) stealPausedSandboxForPool(
	ctx context.Context,
	key db.SandboxPoolKey,
	newRecord db.EnvironmentSandbox,
	ttl time.Duration,
) (db.SandboxPoolEntry, bool, error) {
	cleanupTimeout := r.poolCleanupTimeout()
	commandTimeout := r.poolCommandTimeout()
	for range 2 {
		stolen, _, claimed, err := r.db.ClaimPausedSandboxForPoolSteal(ctx, key)
		if err != nil || !claimed || stolen.ProviderSandboxID == nil || *stolen.ProviderSandboxID == "" {
			return db.SandboxPoolEntry{}, false, err
		}
		providerID := *stolen.ProviderSandboxID
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		if err := r.provider.SetTimeout(cleanupCtx, providerID, ttl); err != nil {
			r.destroyReturningPoolSandbox(cleanupCtx, stolen, providerID, err)
			cancel()
			continue
		}
		if err := r.runSandboxCommand(cleanupCtx, providerID, sandboxSanitizeCommand(), commandTimeout); err != nil {
			r.destroyReturningPoolSandbox(cleanupCtx, stolen, providerID, err)
			cancel()
			continue
		}
		entry, _, transferred, transferErr := r.db.TransferPooledSandboxLease(
			cleanupCtx,
			stolen.OrganizationUUID,
			stolen.WorkspaceUUID,
			stolen.UUID,
			newRecord.UUID,
		)
		if transferErr != nil || !transferred {
			r.destroyReturningPoolSandbox(cleanupCtx, stolen, providerID, transferErr)
			cancel()
			continue
		}
		cancel()
		return entry, true, nil
	}
	return db.SandboxPoolEntry{}, false, nil
}

func (r *Runner) CancelSessionSandboxQuiesce(codeSessionUUID string) {
	if r == nil || codeSessionUUID == "" {
		return
	}
	r.quiesce.cancel(codeSessionUUID)
}

type toolCallReadyCoordinator struct {
	mu      sync.Mutex
	waiters map[string][]chan struct{}
}

func (c *toolCallReadyCoordinator) subscribe(sandboxUUID string) (<-chan struct{}, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waiters == nil {
		c.waiters = make(map[string][]chan struct{})
	}
	ch := make(chan struct{})
	c.waiters[sandboxUUID] = append(c.waiters[sandboxUUID], ch)
	return ch, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		list := c.waiters[sandboxUUID]
		for i, item := range list {
			if item == ch {
				c.waiters[sandboxUUID] = append(list[:i], list[i+1:]...)
				if len(c.waiters[sandboxUUID]) == 0 {
					delete(c.waiters, sandboxUUID)
				}
				return
			}
		}
	}
}

func (c *toolCallReadyCoordinator) notify(sandboxUUID string) bool {
	c.mu.Lock()
	list := c.waiters[sandboxUUID]
	delete(c.waiters, sandboxUUID)
	c.mu.Unlock()
	for _, ch := range list {
		close(ch)
	}
	return len(list) > 0
}

const (
	sandboxToolCallReadySubjectPrefix = "oma.sbx."
	sandboxToolCallReadySubjectSuffix = ".ready"
	sandboxPausedSubjectSuffix        = ".paused"
	sandboxToolCallReadyFlushTimeout  = 2 * time.Second
	sandboxPoolReturnedSubject        = "oma.pool.returned"
)

func sandboxToolCallReadySubject(sandboxUUID string) string {
	return sandboxToolCallReadySubjectPrefix + sandboxUUID + sandboxToolCallReadySubjectSuffix
}

func sandboxPausedSubject(sandboxUUID string) string {
	return sandboxToolCallReadySubjectPrefix + sandboxUUID + sandboxPausedSubjectSuffix
}

type sandboxPoolReturnEvent struct {
	OrganizationUUID  string `json:"organization_uuid"`
	WorkspaceUUID     string `json:"workspace_uuid"`
	EnvironmentUUID   string `json:"environment_uuid"`
	Template          string `json:"template"`
	NetworkPolicyHash string `json:"network_policy_hash"`
}

func (r *Runner) startPoolReturnSubscription() func() {
	if r == nil || r.notifications == nil {
		return func() {}
	}
	sub, err := r.notifications.Subscribe(sandboxPoolReturnedSubject, func(msg *nats.Msg) {
		var event sandboxPoolReturnEvent
		if json.Unmarshal(msg.Data, &event) != nil || event.EnvironmentUUID == "" {
			return
		}
		key := db.SandboxPoolKey{
			OrganizationUUID:  event.OrganizationUUID,
			WorkspaceUUID:     event.WorkspaceUUID,
			EnvironmentUUID:   event.EnvironmentUUID,
			Template:          event.Template,
			NetworkPolicyHash: event.NetworkPolicyHash,
		}
		r.poolNotifier.InvalidateLiveCache(key)
		r.poolNotifier.NotifyReturned(key)
	})
	if err != nil || sub == nil {
		return func() {}
	}
	return func() {
		_ = sub.Unsubscribe()
	}
}

func (r *Runner) notifyPoolReturned(key db.SandboxPoolKey) {
	if r == nil {
		return
	}
	r.poolNotifier.NotifyReturned(key)
	if r.notifications == nil {
		return
	}
	payload, err := json.Marshal(sandboxPoolReturnEvent{
		OrganizationUUID:  key.OrganizationUUID,
		WorkspaceUUID:     key.WorkspaceUUID,
		EnvironmentUUID:   key.EnvironmentUUID,
		Template:          key.Template,
		NetworkPolicyHash: key.NetworkPolicyHash,
	})
	if err != nil {
		return
	}
	if err := r.notifications.Publish(sandboxPoolReturnedSubject, payload); err != nil && r.logger != nil {
		r.logger.Warn("sandbox pool return notification failed", "environment_id", key.EnvironmentUUID, "error", err)
	}
}

func (r *Runner) NotifySandboxToolCallReady(sandboxUUID string) {
	if r == nil || sandboxUUID == "" {
		return
	}
	r.toolCallReady.notify(sandboxUUID)
	if r.notifications != nil {
		if err := r.notifications.Publish(sandboxToolCallReadySubject(sandboxUUID), nil); err != nil && r.logger != nil {
			r.logger.Warn("sandbox tool call ready notification failed", "sandbox_id", sandboxUUID, "error", err)
		}
	}
}

func (r *Runner) NotifySandboxToolCallReadyLocalFirst(sandboxUUID string) bool {
	if r == nil || sandboxUUID == "" {
		return false
	}
	if r.toolCallReady.notify(sandboxUUID) {
		return true
	}
	if r.notifications != nil {
		if err := r.notifications.Publish(sandboxToolCallReadySubject(sandboxUUID), nil); err != nil && r.logger != nil {
			r.logger.Warn("sandbox tool call ready notification failed", "sandbox_id", sandboxUUID, "error", err)
		}
	}
	return false
}

func (r *Runner) notifySandboxPaused(ctx context.Context, sandboxUUID string) {
	if r == nil || sandboxUUID == "" || r.notifications == nil {
		return
	}
	if err := r.notifications.Publish(sandboxPausedSubject(sandboxUUID), nil); err != nil {
		if r.logger != nil {
			r.logger.Warn("sandbox pause notification failed", "sandbox_id", sandboxUUID, "error", err)
		}
		return
	}
	flushCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_ = r.notifications.FlushWithContext(flushCtx)
	cancel()
}

func (r *Runner) QuiesceRunningSandbox(ctx context.Context, code db.CodeSession, sandbox db.EnvironmentSandbox) error {
	if r == nil || !r.cfg.SandboxLifecycle.IdlePauseEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return nil
	}
	if r.cfg.SandboxLifecycle.IdlePauseGrace > 0 || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return r.QuiesceSessionSandbox(ctx, code)
	}
	mu := r.quiesce.lock(code.UUID)
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	return r.pauseSessionSandbox(ctx, sandbox, *sandbox.ProviderSandboxID, "tool_quiescent")
}

func (r *Runner) QuiesceSessionSandbox(ctx context.Context, code db.CodeSession) error {
	if r == nil || !r.cfg.SandboxLifecycle.IdlePauseEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return nil
	}
	graceCtx := ctx
	if grace := r.cfg.SandboxLifecycle.IdlePauseGrace; grace > 0 {
		var cleanup func()
		graceCtx, cleanup = r.quiesce.schedule(code.UUID, ctx)
		defer cleanup()
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-graceCtx.Done():
			return nil
		case <-timer.C:
		}
	}
	mu := r.quiesce.lock(code.UUID)
	mu.Lock()
	defer mu.Unlock()
	if graceCtx.Err() != nil {
		return nil
	}
	sandbox, err := r.db.GetResumableEnvironmentSandboxForCodeSession(graceCtx, code.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if sandbox.State != "running" || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return nil
	}
	return r.pauseSessionSandbox(graceCtx, sandbox, *sandbox.ProviderSandboxID, "tool_quiescent")
}

func (r *Runner) hasRemotePendingWaiter(ctx context.Context, key db.SandboxPoolKey) bool {
	return r.poolNotifier.cachedHasPending(key, func() (int, error) {
		count, err := r.db.CountPendingCreatingSandboxesForKey(ctx, key)
		return int(count), err
	})
}

func (r *Runner) pauseSessionSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID, reason string) error {
	poolKey, hasPoolKey := r.resolvePoolKeyForSandbox(ctx, sandbox, providerID)
	if r.cfg.SandboxLifecycle.PoolEnabled && hasPoolKey && sandbox.PoolEntryUUID != nil && *sandbox.PoolEntryUUID != "" {
		if releaseHandoff, ok := r.poolNotifier.TryClaimHandoffSlot(poolKey); ok {
			handedOff, handoffErr := r.handoffRunningSandboxToPool(ctx, sandbox, providerID, poolKey, releaseHandoff)
			if handedOff || handoffErr != nil {
				return handoffErr
			}
		}
		if r.hasRemotePendingWaiter(ctx, poolKey) {
			released, releaseErr := r.releaseRunningSandboxToWarmPool(ctx, sandbox, providerID)
			if released || releaseErr != nil {
				return releaseErr
			}
		}
	}
	_, paused, err := r.db.TryPauseSandboxIfIdle(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !paused {
		return err
	}
	r.notifySandboxPaused(ctx, sandbox.UUID)
	if err := r.pauseProviderWithRetry(ctx, sandbox, providerID); err != nil {
		r.destroyUnpausableSandbox(ctx, sandbox, providerID, err)
		return err
	}
	latest, attrErr := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if attrErr == nil && latest.State == "running" {
		_ = r.provider.SetTimeout(context.WithoutCancel(ctx), providerID, r.sandboxTimeout())
		return nil
	}
	recordSandboxPauseAction(ctx, reason)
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
			latest, attrErr := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
			if attrErr == nil && latest.State != "paused" {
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

func (r *Runner) destroyUnpausableSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string, cause error) {
	r.destroyPoolSandboxAndSettle(ctx, sandbox, providerID, "destroy sandbox that failed pause", "pause_failed", cause)
}

func (r *Runner) shouldExtendBeforePoolSanitize(sandbox db.EnvironmentSandbox, now time.Time) bool {
	if sandbox.State != "running" || sandbox.LeaseExpiresAt == nil {
		return true
	}
	margin := min(r.sandboxTimeout()/2, 15*time.Second)
	return sandbox.LeaseExpiresAt.Sub(now) < margin
}

type poolReturnTiming struct {
	beginMs    int64
	extendMs   int64
	sanitizeMs int64
}

func (r *Runner) beginAndSanitizeRunningSandbox(ctx context.Context, sandbox *db.EnvironmentSandbox, providerID string) (poolReturnTiming, bool, bool, error) {
	var timing poolReturnTiming
	t0 := time.Now()
	_, began, err := r.db.BeginSandboxPoolReturn(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	timing.beginMs = time.Since(t0).Milliseconds()
	if err != nil || !began {
		return timing, false, false, err
	}
	if r.shouldExtendBeforePoolSanitize(*sandbox, time.Now()) {
		t1 := time.Now()
		if err := r.provider.SetTimeout(ctx, providerID, r.sandboxTimeout()); err != nil {
			r.destroyReturningPoolSandbox(ctx, *sandbox, providerID, err)
			return timing, false, true, nil
		}
		timing.extendMs = time.Since(t1).Milliseconds()
		nextLease := time.Now().UTC().Add(r.sandboxTimeout())
		sandbox.LeaseExpiresAt = &nextLease
	}
	t2 := time.Now()
	if err := r.runSandboxCommand(ctx, providerID, sandboxSanitizeCommand(), r.poolCommandTimeout()); err != nil {
		r.destroyReturningPoolSandbox(ctx, *sandbox, providerID, err)
		return timing, false, true, nil
	}
	timing.sanitizeMs = time.Since(t2).Milliseconds()
	return timing, true, false, nil
}

func (r *Runner) logPoolReturnTiming(ctx context.Context, sandboxID, mode string, timing poolReturnTiming, finishMs int64) {
	if r.logger == nil {
		return
	}
	r.logger.InfoContext(ctx, "sandbox pool return timing",
		"sandbox_id", sandboxID,
		"mode", mode,
		"begin_ms", timing.beginMs,
		"extend_ms", timing.extendMs,
		"sanitize_ms", timing.sanitizeMs,
		"finish_ms", finishMs,
	)
}

func (r *Runner) releaseRunningSandboxToWarmPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.poolCleanupTimeout())
	defer cancel()
	timing, sanitized, handled, err := r.beginAndSanitizeRunningSandbox(cleanupCtx, &sandbox, providerID)
	if !sanitized {
		return handled, err
	}
	tFinish := time.Now()
	ok, finishErr := r.finishSanitizedSandboxToPool(cleanupCtx, sandbox, providerID, false)
	if ok {
		r.logPoolReturnTiming(cleanupCtx, sandbox.ExternalID, "cross_pod_warm", timing, time.Since(tFinish).Milliseconds())
	}
	return ok, finishErr
}

func (r *Runner) handoffRunningSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string, poolKey db.SandboxPoolKey, releaseHandoff func()) (bool, error) {
	defer releaseHandoff()
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.poolCleanupTimeout())
	defer cancel()
	warmPrefetchDone := make(chan struct{})
	go func() {
		defer close(warmPrefetchDone)
		_ = r.hasRemotePendingWaiter(cleanupCtx, poolKey)
	}()
	timing, sanitized, handled, err := r.beginAndSanitizeRunningSandbox(cleanupCtx, &sandbox, providerID)
	if !sanitized {
		return handled, err
	}
	tFinish := time.Now()
	reply := make(chan error, 1)
	if r.poolNotifier.TryDeliverHandoff(poolKey, sandboxPoolHandoff{
		oldSandbox:        sandbox,
		providerSandboxID: providerID,
		reply:             reply,
	}) {
		select {
		case transferErr := <-reply:
			if transferErr == nil {
				recordSandboxPauseAction(cleanupCtx, "pool_return")
				r.logPoolReturnTiming(cleanupCtx, sandbox.ExternalID, "same_pod_handoff", timing, time.Since(tFinish).Milliseconds())
				return true, nil
			}
			if !errors.Is(transferErr, context.Canceled) && !errors.Is(transferErr, context.DeadlineExceeded) && !errors.Is(transferErr, errPoolHandoffRejected) {
				r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, transferErr)
				return true, nil
			}
		case <-cleanupCtx.Done():
			r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, cleanupCtx.Err())
			return true, nil
		}
	}
	select {
	case <-warmPrefetchDone:
	case <-cleanupCtx.Done():
	}
	pauseBeforeRelease := !r.hasRemotePendingWaiter(cleanupCtx, poolKey)
	ok, finishErr := r.finishSanitizedSandboxToPool(cleanupCtx, sandbox, providerID, pauseBeforeRelease)
	if ok {
		mode := "cross_pod_warm"
		if pauseBeforeRelease {
			mode = "pool_pause"
		}
		r.logPoolReturnTiming(cleanupCtx, sandbox.ExternalID, mode, timing, time.Since(tFinish).Milliseconds())
	}
	return ok, finishErr
}

func (r *Runner) shouldExtendBeforeCrossPodWarmRelease(sandbox db.EnvironmentSandbox, now time.Time) bool {
	if sandbox.LeaseExpiresAt == nil {
		return true
	}
	minRemaining := min(r.sandboxTimeout(), poolCrossPodWarmMinRemaining)
	return sandbox.LeaseExpiresAt.Sub(now) < minRemaining
}

func (r *Runner) finishSanitizedSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string, pauseBeforeRelease bool) (bool, error) {
	maxIdle := r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv
	warmLease := min(r.sandboxTimeout(), poolCrossPodWarmLease)
	if !pauseBeforeRelease {
		_, maxCap := r.poolActiveCapBounds()
		maxIdle = max(maxIdle, maxCap)
	}
	var (
		released db.SandboxPoolEntry
		victims  []db.SandboxPoolEntry
		ok       bool
		err      error
	)
	if !pauseBeforeRelease {
		if r.shouldExtendBeforeCrossPodWarmRelease(sandbox, time.Now()) {
			if setErr := r.provider.SetTimeout(ctx, providerID, warmLease); setErr != nil {
				r.destroyReturningPoolSandbox(ctx, sandbox, providerID, setErr)
				return false, nil
			}
		}
		released, victims, ok, err = r.db.RetractAndReleaseSandboxToPool(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, maxIdle)
		if err != nil || !ok {
			r.destroyReturningPoolSandbox(ctx, sandbox, providerID, err)
			return false, err
		}
	} else {
		var retracted bool
		_, retracted, err = r.db.RetractSandboxForPoolReturn(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
		if err != nil || !retracted {
			r.destroyReturningPoolSandbox(ctx, sandbox, providerID, err)
			return false, err
		}
		if err := r.provider.Pause(ctx, providerID); err != nil {
			r.destroyDirtyPoolSandbox(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID, err)
			return false, nil
		}
		released, victims, ok, err = r.db.CompletePoolSandboxReturn(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, maxIdle)
		if err != nil || !ok {
			r.destroyDirtyPoolSandbox(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID, err)
			return false, nil
		}
	}
	r.notifyPoolReturned(db.SandboxPoolKey{
		OrganizationUUID:  released.OrganizationUUID,
		WorkspaceUUID:     released.WorkspaceUUID,
		EnvironmentUUID:   released.EnvironmentUUID,
		Template:          released.Template,
		NetworkPolicyHash: released.NetworkPolicyHash,
	})
	recordSandboxPauseAction(ctx, "pool_return")
	for _, victim := range victims {
		r.poolKeys.Delete(victim.ProviderSandboxID)
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
		if killErr := r.provider.Kill(killCtx, victim.ProviderSandboxID); killErr == nil {
			_ = r.db.MarkPoolSandboxDestroyed(killCtx, victim.OrganizationUUID, victim.WorkspaceUUID, victim.UUID)
		}
		cancel()
	}
	return true, nil
}

func (r *Runner) ReturnSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox) (bool, error) {
	if r == nil || !r.cfg.SandboxLifecycle.PoolEnabled || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return false, nil
	}
	if sandbox.PoolEntryUUID == nil || *sandbox.PoolEntryUUID == "" {
		return false, nil
	}
	return r.returnSandboxToPool(ctx, sandbox, *sandbox.ProviderSandboxID)
}

func (r *Runner) CompleteIdleSandboxPoolReturn(ctx context.Context, target db.SandboxReclaimTarget) (bool, error) {
	if r == nil || target.ProviderSandboxID == "" {
		return false, nil
	}
	sandbox := db.EnvironmentSandbox{
		UUID:              target.SandboxUUID,
		OrganizationUUID:  target.OrganizationUUID,
		WorkspaceUUID:     target.WorkspaceUUID,
		ProviderSandboxID: &target.ProviderSandboxID,
	}
	return r.completeReturningSandboxToPool(ctx, sandbox, target.ProviderSandboxID)
}

func (r *Runner) returnSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.poolCleanupTimeout())
	defer cancel()
	_, began, err := r.db.BeginSandboxPoolReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !began {
		return false, err
	}
	return r.completeReturningSandboxToPool(cleanupCtx, sandbox, providerID)
}

func (r *Runner) completeReturningSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.poolCleanupTimeout())
	defer cancel()
	if err := r.provider.SetTimeout(cleanupCtx, providerID, r.sandboxTimeout()); err != nil {
		r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, err)
		return false, nil
	}
	if err := r.runSandboxCommand(cleanupCtx, providerID, sandboxSanitizeCommand(), r.poolCommandTimeout()); err != nil {
		r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, err)
		return false, nil
	}
	return r.finishSanitizedSandboxToPool(cleanupCtx, sandbox, providerID, true)
}

func (r *Runner) destroyReturningPoolSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string, cause error) {
	r.destroyPoolSandboxAndSettle(ctx, sandbox, providerID, "destroy sandbox that failed pool sanitize or resume", "pool_sanitize_failed", cause)
}

func (r *Runner) destroyPoolSandboxAndSettle(ctx context.Context, sandbox db.EnvironmentSandbox, providerID, message, stopReason string, cause error) {
	poolKey, hasPoolKey := r.poolKeyForSandbox(providerID)
	r.poolKeys.Delete(providerID)
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
	defer cancel()
	r.logger.WarnContext(killCtx, message, "organization_id", sandbox.OrganizationUUID, "workspace_id", sandbox.WorkspaceUUID, "sandbox_id", sandbox.UUID, "error", cause)
	_ = r.db.MarkPoolSandboxDraining(killCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID)
	if err := r.provider.Kill(killCtx, providerID); err == nil {
		_ = r.db.MarkPoolSandboxDestroyedByProviderID(killCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID)
		_, _, _ = r.db.TransitionSandboxPhase(killCtx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID,
			WorkspaceUUID:    sandbox.WorkspaceUUID,
			SandboxUUID:      sandbox.UUID,
			NextState:        "stopped",
			NextPhase:        db.SandboxPhaseTerminal,
			StopReason:       &stopReason,
		})
	}
	if hasPoolKey {
		r.poolNotifier.InvalidateLiveCache(poolKey)
		r.notifyPoolReturned(poolKey)
	}
}

func (r *Runner) destroyDirtyPoolSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerID string, cause error) {
	poolKey, hasPoolKey := r.poolKeyForSandbox(providerID)
	r.poolKeys.Delete(providerID)
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
	defer cancel()
	r.logger.WarnContext(killCtx, "destroy sandbox that failed pool pause or release", "organization_id", organizationUUID, "workspace_id", workspaceUUID, "error", cause)
	_ = r.db.MarkPoolSandboxDraining(killCtx, organizationUUID, workspaceUUID, providerID)
	if err := r.provider.Kill(killCtx, providerID); err == nil {
		_ = r.db.MarkPoolSandboxDestroyedByProviderID(killCtx, organizationUUID, workspaceUUID, providerID)
	}
	if hasPoolKey {
		r.poolNotifier.InvalidateLiveCache(poolKey)
		r.notifyPoolReturned(poolKey)
	}
}

func (r *Runner) sandboxTimeout() time.Duration {
	if r.cfg.E2B.SandboxTimeout > 0 {
		return r.cfg.E2B.SandboxTimeout
	}
	return 20 * time.Second
}
