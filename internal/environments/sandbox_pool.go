package environments

import (
	"context"
	"errors"
	"sync"
	"time"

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

const poolBaselineFilePath = "/run/oma-pool-baseline.sha256"

func poolBaselineDigestSnippet() string {
	return "{\n" +
		"  if [ -f /var/lib/dpkg/status ]; then sha256sum /var/lib/dpkg/status; fi\n" +
		"  for dir in /usr/local/bin /usr/local/lib /usr/lib/node_modules /usr/lib/python3/dist-packages /opt/env-runner; do\n" +
		"    if [ -d \"$dir\" ]; then find \"$dir\" -maxdepth 5 -printf '%p|%y|%s|%T@\\n' 2>/dev/null | LC_ALL=C sort; fi\n" +
		"  done\n" +
		"} | sha256sum | cut -d ' ' -f 1"
}

func writePoolBaselineCommand() string {
	return "set -eu\n" +
		"mkdir -p /run\n" +
		"digest=$(" + poolBaselineDigestSnippet() + ")\n" +
		"printf '%s\\n' \"$digest\" > " + poolBaselineFilePath + ".tmp\n" +
		"mv -f " + poolBaselineFilePath + ".tmp " + poolBaselineFilePath + "\n"
}

func sandboxSanitizeCommand() string {
	return "set -eu\n" +
		"pid1_exe=$(readlink -f /proc/1/exe 2>/dev/null || true)\n" +
		"list_non_self_pids() {\n" +
		"  ps -eo pid=,ppid=,args= | awk -v self=\"$$\" '\n" +
		"    { pid=$1; ppid[pid]=$2; $1=\"\"; $2=\"\"; cmd[pid]=$0 }\n" +
		"    END {\n" +
		"      keep[1]=1; cur=self;\n" +
		"      while (cur > 1 && !(cur in keep)) { keep[cur]=1; cur=ppid[cur] }\n" +
		"      desc[self]=1; changed=1;\n" +
		"      while (changed) {\n" +
		"        changed=0;\n" +
		"        for (p in ppid) {\n" +
		"          if (!(p in desc) && (ppid[p] in desc)) { desc[p]=1; changed=1 }\n" +
		"        }\n" +
		"      }\n" +
		"      for (p in ppid) {\n" +
		"        if ((p in keep) || (p in desc)) continue;\n" +
		"        if (cmd[p] ~ /^[[:space:]]*\\[/ ) continue;\n" +
		"        print p;\n" +
		"      }\n" +
		"    }'\n" +
		"}\n" +
		"wait_pids_gone() {\n" +
		"  pids=\"$1\"\n" +
		"  tries=\"$2\"\n" +
		"  for _ in $(seq 1 \"$tries\"); do\n" +
		"    alive=\"\"\n" +
		"    for p in $pids; do\n" +
		"      if [ -d \"/proc/$p\" ]; then\n" +
		"        alive=\"$alive $p\"\n" +
		"      fi\n" +
		"    done\n" +
		"    [ -n \"$alive\" ] || return 0\n" +
		"    pids=\"$alive\"\n" +
		"    sleep 0.02\n" +
		"  done\n" +
		"  return 1\n" +
		"}\n" +
		"list_pids_by_exe() {\n" +
		"  pattern=\"$1\"\n" +
		"  for pid in $(list_non_self_pids); do\n" +
		"    [ -e \"/proc/$pid\" ] || continue\n" +
		"    exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || true)\n" +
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
		"    if wait_pids_gone \"$pids\" 15; then return 0; fi\n" +
		"  fi\n" +
		"  return 1\n" +
		"}\n" +
		"stop_pids_by_exe '*/environment-manager*' 1 2 || exit 11\n" +
		"list_stray_pids() {\n" +
		"  for pid in $(list_non_self_pids); do\n" +
		"    [ -e \"/proc/$pid\" ] || continue\n" +
		"    exe=$(readlink -f \"/proc/$pid/exe\" 2>/dev/null || true)\n" +
		"    if [ -n \"$pid1_exe\" ] && [ \"$exe\" = \"$pid1_exe\" ]; then continue; fi\n" +
		"    case \"$exe\" in /opt/rclone/rclone-filestore*|/usr/local/bin/envd*) continue ;; esac\n" +
		"    printf '%s\\n' \"$pid\"\n" +
		"  done\n" +
		"}\n" +
		"stray=$(list_stray_pids)\n" +
		"if [ -n \"$stray\" ]; then\n" +
		"  kill -TERM $stray 2>/dev/null || true\n" +
		"  if ! wait_pids_gone \"$stray\" 2; then\n" +
		"    kill -KILL $stray 2>/dev/null || true\n" +
		"    wait_pids_gone \"$stray\" 10 || true\n" +
		"  fi\n" +
		"  if [ -n \"$(list_stray_pids)\" ]; then exit 12; fi\n" +
		"fi\n" +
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
		"stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 100 || exit 15\n" +
		"unmount_once() {\n" +
		"  target=\"$1\"\n" +
		"  if command -v fusermount3 >/dev/null 2>&1; then\n" +
		"    fusermount3 -u \"$target\" 2>/dev/null && return 0\n" +
		"  fi\n" +
		"  if command -v fusermount >/dev/null 2>&1; then\n" +
		"    fusermount -u \"$target\" 2>/dev/null && return 0\n" +
		"  fi\n" +
		"  umount \"$target\" 2>/dev/null\n" +
		"}\n" +
		"unmount_strict() {\n" +
		"  target=\"$1\"\n" +
		"  mountpoint -q \"$target\" 2>/dev/null || return 0\n" +
		"  for _ in $(seq 1 25); do\n" +
		"    if unmount_once \"$target\"; then\n" +
		"      return 0\n" +
		"    fi\n" +
		"    if ! mountpoint -q \"$target\" 2>/dev/null; then\n" +
		"      return 0\n" +
		"    fi\n" +
		"    sleep 0.02\n" +
		"  done\n" +
		"  printf 'unmount_strict failed: %s\\n' \"$target\" >&2\n" +
		"  return 1\n" +
		"}\n" +
		"for target in /mnt/user-data/outputs /mnt/session/outputs /mnt/session/uploads /mnt/transcripts /mnt/user-data/tool_results /root/.claude/skills /mnt/memory/*; do\n" +
		"  [ -e \"$target\" ] || continue\n" +
		"  unmount_strict \"$target\" || exit 13\n" +
		"done\n" +
		"while read -r _ mp fstype _; do\n" +
		"  case \"$fstype\" in fuse.rclone*) unmount_strict \"$mp\" || exit 14 ;; esac\n" +
		"done < /proc/mounts\n" +
		"if grep -q ' fuse.rclone' /proc/mounts 2>/dev/null; then exit 16; fi\n" +
		"for dir in /home/user /tmp /var/tmp /dev/shm; do\n" +
		"  mkdir -p \"$dir\"\n" +
		"  find \"$dir\" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +\n" +
		"done\n" +
		"rm -rf /root/.claude/MEMORY.md /root/.claude/skills /root/.cache /root/.local /root/.npm /root/.pip /root/.cargo /root/.gem /root/go\n" +
		"mkdir -p /root/.claude/skills\n" +
		"if [ -f " + poolBaselineFilePath + " ]; then\n" +
		"  expected=$(cat " + poolBaselineFilePath + ")\n" +
		"  actual=$(" + poolBaselineDigestSnippet() + ")\n" +
		"  if [ \"$actual\" != \"$expected\" ]; then exit 17; fi\n" +
		"fi\n"
}

const (
	poolScaleUpWaitWindow  = 250 * time.Millisecond
	poolReuseWaitWindow    = 1500 * time.Millisecond
	poolCreateGatePollWait = 50 * time.Millisecond
)

type SandboxPoolCoordinator struct {
	mu       sync.Mutex
	waiters  map[db.SandboxPoolKey][]chan struct{}
	creating map[db.SandboxPoolKey]int
}

func (c *SandboxPoolCoordinator) enqueueWaiter(key db.SandboxPoolKey) chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waiters == nil {
		c.waiters = make(map[db.SandboxPoolKey][]chan struct{})
	}
	ch := make(chan struct{})
	c.waiters[key] = append(c.waiters[key], ch)
	return ch
}

func (c *SandboxPoolCoordinator) removeWaiter(key db.SandboxPoolKey, target chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	queue := c.waiters[key]
	for i, ch := range queue {
		if ch == target {
			c.waiters[key] = append(queue[:i], queue[i+1:]...)
			if len(c.waiters[key]) == 0 {
				delete(c.waiters, key)
			}
			return
		}
	}
}

func (c *SandboxPoolCoordinator) NotifyReturned(key db.SandboxPoolKey) {
	c.mu.Lock()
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
	c.mu.Lock()
	if c.creating == nil {
		c.creating = make(map[db.SandboxPoolKey]int)
	}
	if c.creating[key] > 0 {
		c.mu.Unlock()
		return nil, false
	}
	c.creating[key]++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.creating[key] > 0 {
				c.creating[key]--
			}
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
	if maxWait <= 0 {
		return false
	}
	ch := c.enqueueWaiter(key)
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		c.removeWaiter(key, ch)
		return false
	case <-ch:
		return true
	case <-timer.C:
		c.removeWaiter(key, ch)
		return false
	}
}

func (c *SandboxPoolCoordinator) AcquireOrClaimCreate(
	ctx context.Context,
	key db.SandboxPoolKey,
	softCap int,
	countLive func() (int, error),
	tryAcquire func() (db.SandboxPoolEntry, bool, error),
) (db.SandboxPoolEntry, bool, func(), error) {
	if softCap <= 0 {
		softCap = 2
	}
	startedAt := time.Now()
	for {
		entry, hit, err := tryAcquire()
		if err != nil || hit {
			return entry, hit, nil, err
		}
		live := c.currentCreating(key)
		if countLive != nil {
			dbLive, countErr := countLive()
			if countErr != nil {
				return db.SandboxPoolEntry{}, false, nil, countErr
			}
			live += dbLive
		}
		if live == 0 {
			if endCreate, ok := c.TryBeginCreate(key); ok {
				return db.SandboxPoolEntry{}, false, endCreate, nil
			}
		}
		waitBudget := poolScaleUpWaitWindow
		if live >= softCap {
			waitBudget = poolReuseWaitWindow
		}
		remaining := waitBudget - time.Since(startedAt)
		if remaining <= 0 {
			if endCreate, ok := c.TryBeginCreate(key); ok {
				return db.SandboxPoolEntry{}, false, endCreate, nil
			}
			remaining = poolCreateGatePollWait
		}
		if !c.WaitForReturn(ctx, key, remaining) && ctx.Err() != nil {
			return db.SandboxPoolEntry{}, false, nil, ctx.Err()
		}
	}
}

func (r *Runner) provisionOrAcquireProviderSandbox(
	ctx context.Context,
	record *db.EnvironmentSandbox,
	env db.Environment,
	work *db.EnvironmentWork,
	resolution e2bruntime.Resolution,
	poolable bool,
) (string, bool, error) {
	providerSandboxID, poolEntryUUID, reusedFromPool, endCreate, err := r.acquirePooledSandbox(ctx, *record, *work, resolution, poolable)
	if err != nil {
		return "", false, err
	}
	if reusedFromPool {
		record.PoolEntryUUID = &poolEntryUUID
		return providerSandboxID, true, nil
	}
	sandbox, createErr := r.provider.Create(ctx, env, work, resolution)
	if createErr != nil {
		if endCreate != nil {
			endCreate()
		}
		return "", false, createErr
	}
	providerSandboxID = sandbox.ID
	if endCreate != nil {
		r.registerNewPoolSandbox(ctx, record, sandboxPoolKeyFor(*work, resolution), providerSandboxID, endCreate)
	}
	return providerSandboxID, false, nil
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
	}
	recordPoolAcquisition(ctx, "created")
}

func (r *Runner) recordPoolBaselineIfNeeded(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID string, reusedFromPool bool) error {
	if reusedFromPool || record.PoolEntryUUID == nil || *record.PoolEntryUUID == "" || providerSandboxID == "" {
		return nil
	}
	return r.runSandboxCommand(ctx, providerSandboxID, writePoolBaselineCommand(), 10*time.Second)
}

func (r *Runner) acquirePooledSandbox(
	ctx context.Context,
	record db.EnvironmentSandbox,
	work db.EnvironmentWork,
	resolution e2bruntime.Resolution,
	poolable bool,
) (string, string, bool, func(), error) {
	if !poolable || !r.cfg.SandboxLifecycle.PoolEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return "", "", false, nil, nil
	}
	key := sandboxPoolKeyFor(work, resolution)
	ttl := r.sandboxTimeout()
	countLive := func() (int, error) {
		count, err := r.db.CountLivePooledSandboxesForKey(ctx, key)
		return int(count), err
	}
	entry, hit, endCreate, err := r.poolNotifier.AcquireOrClaimCreate(ctx, key, r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv, countLive, func() (db.SandboxPoolEntry, bool, error) {
		for range 4 {
			candidate, ok, acquireErr := r.db.AcquirePooledSandbox(ctx, key, record.UUID)
			if acquireErr != nil || !ok {
				return db.SandboxPoolEntry{}, false, acquireErr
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
	})
	if err != nil {
		return "", "", false, nil, err
	}
	if hit {
		recordPoolAcquisition(ctx, "reused")
		return entry.ProviderSandboxID, entry.UUID, true, nil, nil
	}
	return "", "", false, endCreate, nil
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

func (c *toolCallReadyCoordinator) notify(sandboxUUID string) {
	c.mu.Lock()
	list := c.waiters[sandboxUUID]
	delete(c.waiters, sandboxUUID)
	c.mu.Unlock()
	for _, ch := range list {
		close(ch)
	}
}

func (r *Runner) NotifySandboxToolCallReady(sandboxUUID string) {
	if r == nil || sandboxUUID == "" {
		return
	}
	r.toolCallReady.notify(sandboxUUID)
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

func (r *Runner) pauseSessionSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID, reason string) error {
	_, paused, err := r.db.TryPauseSandboxIfIdle(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !paused {
		return err
	}
	if err := r.provider.Pause(ctx, providerID); err != nil {
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return nil
		}
		leaseExp := time.Now().UTC().Add(r.sandboxTimeout())
		_, _, _ = r.db.TransitionSandboxPhase(context.WithoutCancel(ctx), db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID,
			WorkspaceUUID:    sandbox.WorkspaceUUID,
			SandboxUUID:      sandbox.UUID,
			NextState:        "running",
			NextPhase:        db.SandboxPhaseIdleRunning,
			LeaseExpiresAt:   &leaseExp,
		})
		return err
	}
	latest, attrErr := r.db.GetSandboxAttribution(context.WithoutCancel(ctx), sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if attrErr == nil && latest.State == "running" {
		_ = r.provider.SetTimeout(context.WithoutCancel(ctx), providerID, r.sandboxTimeout())
		return nil
	}
	recordSandboxPauseAction(ctx, reason)
	return nil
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
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_, began, err := r.db.BeginSandboxPoolReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !began {
		return false, err
	}
	return r.completeReturningSandboxToPool(cleanupCtx, sandbox, providerID)
}

func (r *Runner) completeReturningSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := r.provider.SetTimeout(cleanupCtx, providerID, r.sandboxTimeout()); err != nil {
		r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, err)
		return false, nil
	}
	if err := r.runSandboxCommand(cleanupCtx, providerID, sandboxSanitizeCommand(), 10*time.Second); err != nil {
		r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, err)
		return false, nil
	}
	_, retracted, err := r.db.RetractSandboxForPoolReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !retracted {
		r.destroyReturningPoolSandbox(cleanupCtx, sandbox, providerID, err)
		return false, err
	}
	if err := r.provider.Pause(cleanupCtx, providerID); err != nil {
		r.destroyDirtyPoolSandbox(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID, err)
		return false, nil
	}
	released, victims, ok, err := r.db.CompletePoolSandboxReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv)
	if err != nil || !ok {
		r.destroyDirtyPoolSandbox(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID, err)
		return false, nil
	}
	r.poolNotifier.NotifyReturned(db.SandboxPoolKey{
		OrganizationUUID:  released.OrganizationUUID,
		WorkspaceUUID:     released.WorkspaceUUID,
		EnvironmentUUID:   released.EnvironmentUUID,
		Template:          released.Template,
		NetworkPolicyHash: released.NetworkPolicyHash,
	})
	recordSandboxPauseAction(cleanupCtx, "pool_return")
	for _, victim := range victims {
		r.verifiedManagers.Delete(victim.ProviderSandboxID)
		r.verifiedOutputsAliases.Delete(victim.ProviderSandboxID)
		if killErr := r.provider.Kill(cleanupCtx, victim.ProviderSandboxID); killErr == nil {
			_ = r.db.MarkPoolSandboxDestroyed(cleanupCtx, victim.OrganizationUUID, victim.WorkspaceUUID, victim.UUID)
		}
	}
	return true, nil
}

func (r *Runner) destroyReturningPoolSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string, cause error) {
	r.verifiedManagers.Delete(providerID)
	r.verifiedOutputsAliases.Delete(providerID)
	r.logger.WarnContext(ctx, "destroy sandbox that failed pool sanitize or resume", "organization_id", sandbox.OrganizationUUID, "workspace_id", sandbox.WorkspaceUUID, "sandbox_id", sandbox.UUID, "error", cause)
	_ = r.db.MarkPoolSandboxDraining(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID)
	if err := r.provider.Kill(ctx, providerID); err == nil {
		_ = r.db.MarkPoolSandboxDestroyedByProviderID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, providerID)
		reason := "pool_sanitize_failed"
		_, _, _ = r.db.TransitionSandboxPhase(ctx, db.SandboxPhaseTransition{
			OrganizationUUID: sandbox.OrganizationUUID,
			WorkspaceUUID:    sandbox.WorkspaceUUID,
			SandboxUUID:      sandbox.UUID,
			NextState:        "stopped",
			NextPhase:        db.SandboxPhaseTerminal,
			StopReason:       &reason,
		})
	}
}

func (r *Runner) destroyDirtyPoolSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerID string, cause error) {
	r.verifiedManagers.Delete(providerID)
	r.verifiedOutputsAliases.Delete(providerID)
	r.logger.WarnContext(ctx, "destroy sandbox that failed pool pause or release", "organization_id", organizationUUID, "workspace_id", workspaceUUID, "error", cause)
	_ = r.db.MarkPoolSandboxDraining(ctx, organizationUUID, workspaceUUID, providerID)
	if err := r.provider.Kill(ctx, providerID); err == nil {
		_ = r.db.MarkPoolSandboxDestroyedByProviderID(ctx, organizationUUID, workspaceUUID, providerID)
	}
}

func (r *Runner) sandboxTimeout() time.Duration {
	if r.cfg.E2B.SandboxTimeout > 0 {
		return r.cfg.E2B.SandboxTimeout
	}
	return 20 * time.Second
}
