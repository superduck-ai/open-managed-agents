package environments

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/config"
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

func NetworkPolicyHash(resolved e2bruntime.Resolution) string {
	policy := struct {
		AllowInternetAccess bool     `json:"allow_internet_access"`
		AllowOut            []string `json:"allow_out,omitempty"`
		DenyOut             []string `json:"deny_out,omitempty"`
	}{AllowInternetAccess: resolved.AllowInternetAccess}
	if resolved.Network != nil {
		policy.AllowOut = canonicalNetworkSelector(resolved.Network.AllowOut)
		policy.DenyOut = canonicalNetworkSelector(resolved.Network.DenyOut)
	}
	raw, _ := json.Marshal(policy)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func canonicalNetworkSelector(selector any) []string {
	switch value := selector.(type) {
	case []string:
		if len(value) == 0 {
			return nil
		}
		out := slices.Clone(value)
		slices.Sort(out)
		return slices.Compact(out)
	case string:
		if value != "" {
			return []string{value}
		}
	case nil:
	default:
		if raw, err := json.Marshal(value); err == nil {
			return []string{string(raw)}
		}
	}
	return nil
}

func canPoolSessionResources(resources []db.SessionResource) bool {
	for _, r := range resources {
		if r.ResourceType == sessionresource.GitRepositoryType {
			return false
		}
	}
	return true
}

func poolManagerIdentity(cfg config.EnvironmentManagerArtifactConfig) string {
	if !cfg.Enabled() && cfg.Version == "" && cfg.SHA256 == "" {
		return ""
	}
	return cfg.Version + "|" + cfg.SHA256 + "|" + cfg.URL + "|" + cfg.Path
}

func sandboxPoolKeyFor(work db.EnvironmentWork, env db.Environment, resolution e2bruntime.Resolution) db.SandboxPoolKey {
	return sandboxPoolKeyForManager(work, env, resolution, "")
}

func sandboxPoolKeyForManager(work db.EnvironmentWork, env db.Environment, resolution e2bruntime.Resolution, managerIdentity string) db.SandboxPoolKey {
	policyHash := NetworkPolicyHash(resolution)
	if manifest, provision, err := buildPackageManifest(env.Config); err == nil && provision && len(manifest) > 0 {
		sum := sha256.Sum256(append([]byte(policyHash+"|"), manifest...))
		policyHash = hex.EncodeToString(sum[:])
	}
	if vars, err := environmentVariablesFromConfig(env.Config); err == nil && len(vars) > 0 {
		keys := make([]string, 0, len(vars))
		for k := range vars {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		h := sha256.New()
		_, _ = h.Write([]byte(policyHash))
		_, _ = h.Write([]byte("|env|"))
		for _, k := range keys {
			v := vars[k]
			_, _ = fmt.Fprintf(h, "%d:%s=%d:%s;", len(k), k, len(v), v)
		}
		policyHash = hex.EncodeToString(h.Sum(nil))
	}
	if managerIdentity != "" {
		sum := sha256.Sum256([]byte(policyHash + "|mgr|" + managerIdentity))
		policyHash = hex.EncodeToString(sum[:])
	}
	return db.SandboxPoolKey{
		OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
		EnvironmentUUID: work.EnvironmentUUID, Template: resolution.Template,
		NetworkPolicyHash: policyHash,
	}
}

func (r *Runner) poolKeyForWork(work db.EnvironmentWork, env db.Environment, resolution e2bruntime.Resolution) db.SandboxPoolKey {
	var managerIdentity string
	if r != nil {
		managerIdentity = poolManagerIdentity(r.cfg.EnvironmentRunner.ManagerArtifact)
	}
	return sandboxPoolKeyForManager(work, env, resolution, managerIdentity)
}

func preparePooledResolution(resolution e2bruntime.Resolution, sandboxUUID string) e2bruntime.Resolution {
	resolution = stripPooledResolutionEnvs(resolution)
	meta := make(map[string]string, len(resolution.Metadata)+1)
	maps.Copy(meta, resolution.Metadata)
	if sandboxUUID != "" {
		meta["oma_sandbox_uuid"] = sandboxUUID
	}
	resolution.Metadata = meta
	return resolution
}

func stripPooledResolutionEnvs(resolution e2bruntime.Resolution) e2bruntime.Resolution {
	if len(resolution.Envs) == 0 {
		return resolution
	}
	if _, ok := resolution.Envs["ANTHROPIC_WORK_ID"]; !ok {
		return resolution
	}
	envs := maps.Clone(resolution.Envs)
	delete(envs, "ANTHROPIC_WORK_ID")
	resolution.Envs = envs
	return resolution
}

const (
	poolBaselineFilePath          = "/run/oma-pool-baseline.sha256"
	poolReadonlyPythonPath        = "/home/user/.local/share/oma/python"
	poolDefaultConcurrentCreates  = 2
	poolDefaultActiveCap          = 10
	poolWaitBaseInterval          = 250 * time.Millisecond
	poolWaitMaxInterval           = 1500 * time.Millisecond
	poolKillTimeout               = 30 * time.Second
	sandboxToolCallReadyFlushTime = 2 * time.Second
)

var (
	sandboxCleanupTimeout       = 10 * time.Second
	sandboxKillTimeout          = 15 * time.Second
	sandboxFinishCleanupTimeout = 10 * time.Second
	pauseRetryDelays            = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
)

var poolBaselineDependencyTrees = []string{
	"/usr/local/bin",
	"/usr/local/sbin",
	"/opt/env-runner",
	"/usr/local/lib",
	"/usr/lib/node_modules",
	"/usr/lib/python3/dist-packages",
	"/usr/lib/python3/site-packages",
	"/usr/lib/python3.*/dist-packages",
	"/usr/lib/python3.*/site-packages",
	"/usr/local/share/npm-global",
	"/usr/share/nodejs",
	"/opt/node",
	"/opt/pnpm",
	"/opt/bun",
	"/var/lib/gems",
	poolReadonlyPythonPath,
	"/etc/environment",
	"/etc/hosts",
	"/etc/profile.d",
	"/etc/ld.so.preload",
	"/etc/ld.so.conf.d",
	"/var/spool/cron",
	"/etc/cron.d",
}

func poolBaselineTreeExpression(root, rel string) string {
	if root == "" {
		return rel
	}
	return shellQuote(strings.TrimRight(root, "/")) + rel
}

func poolBaselineFunctionsForRoot(root string) string {
	dpkgStatus := poolBaselineTreeExpression(root, "/var/lib/dpkg/status")
	trees := make([]string, len(poolBaselineDependencyTrees))
	for i, tree := range poolBaselineDependencyTrees {
		trees[i] = poolBaselineTreeExpression(root, tree)
	}
	joinedTrees := strings.Join(trees, " ")
	return `is_valid_sha256() {
  case "$1" in
    ` + strings.Repeat("[0-9a-f]", 64) + `) return 0 ;;
    *) return 1 ;;
  esac
}
pool_compute_baseline_digest() {
  _raw=$(mktemp) || return 1
  _links=$(mktemp) || { rm -f -- "$_raw"; return 1; }
  _sorted=$(mktemp) || { rm -f -- "$_raw" "$_links"; return 1; }
  _rc=0
  {
    if [ -f ` + dpkgStatus + ` ]; then
      if stat -c '%i|%s|%Y|%Z' ` + dpkgStatus + ` >/dev/null 2>&1; then
        stat -c '%i|%s|%Y|%Z' ` + dpkgStatus + ` || exit 1
      else
        stat -f '%i|%z|%Fm|%Fc' ` + dpkgStatus + ` || exit 1
      fi
    fi
    if find / -maxdepth 0 -printf '' >/dev/null 2>&1; then
      _gnu=1
    else
      _gnu=0
    fi
    for p in ` + joinedTrees + `; do
      [ -e "$p" ] || [ -L "$p" ] || continue
      if [ "$_gnu" = "1" ]; then
        find "$p" -printf '%p|%y|%i|%m|%s|%T@|%C@|%l\n' || exit 1
      else
        find "$p" -exec stat -f '%N|%HT|%i|%Lp|%z|%Fm|%Fc|%Y' {} + || exit 1
      fi
      find "$p" -type l -print > "$_links" || exit 1
      while IFS= read -r _lnk; do
        [ -n "$_lnk" ] || continue
        [ -e "$_lnk" ] || exit 1
        _target=$(readlink -f "$_lnk") || exit 1
        [ -n "$_target" ] && [ "$_target" != "/" ] || exit 1
        if [ "$_gnu" = "1" ]; then
          find "$_target" -printf 'LINK:%p|%y|%i|%m|%s|%T@|%C@|%l\n' || exit 1
        else
          find "$_target" -exec stat -f 'LINK:%N|%HT|%i|%Lp|%z|%Fm|%Fc|%Y' {} + || exit 1
        fi
      done < "$_links" || exit 1
    done
  } > "$_raw" || _rc=$?
  if [ "$_rc" -ne 0 ]; then rm -f -- "$_raw" "$_links" "$_sorted"; return 1; fi
  LC_ALL=C sort "$_raw" > "$_sorted" || { rm -f -- "$_raw" "$_links" "$_sorted"; return 1; }
  if command -v sha256sum >/dev/null 2>&1; then
    _sum=$(sha256sum "$_sorted") || { rm -f -- "$_raw" "$_links" "$_sorted"; return 1; }
  else
    _sum=$(shasum -a 256 "$_sorted") || { rm -f -- "$_raw" "$_links" "$_sorted"; return 1; }
  fi
  rm -f -- "$_raw" "$_links" "$_sorted"
  _digest=${_sum%% *}
  is_valid_sha256 "$_digest" || return 1
  printf '%s\n' "$_digest"
}`
}

func writePoolBaselineCommandForRoot(root, baselineFile string) string {
	roPython := poolBaselineTreeExpression(root, poolReadonlyPythonPath)
	runDir := poolBaselineTreeExpression(root, "/run")
	mountBlock := ""
	if root == "" {
		mountBlock = `if [ -d ` + roPython + ` ] && ! awk '$5 == "` + poolReadonlyPythonPath + `" { found=1 } END { exit !found }' /proc/self/mountinfo 2>/dev/null; then
  mount --bind ` + roPython + ` ` + roPython + ` && { mount -o remount,bind,ro ` + roPython + ` || { umount ` + roPython + ` 2>/dev/null || true; exit 1; }; }
fi
`
	}
	return "set -eu\nmkdir -p " + runDir + "\n" +
		mountBlock +
		poolBaselineFunctionsForRoot(root) + "\n" +
		"digest=$(pool_compute_baseline_digest)\n" +
		"is_valid_sha256 \"$digest\"\n" +
		"printf '%s\\n' \"$digest\" > " + shellQuote(baselineFile+".tmp") + " && mv -f " + shellQuote(baselineFile+".tmp") + " " + shellQuote(baselineFile) + "\n"
}

func writePoolBaselineCommand() string {
	return writePoolBaselineCommandForRoot("", poolBaselineFilePath)
}

//go:embed scripts/pool_sanitize.sh
var poolSanitizeScriptTemplate string

func buildPoolSanitizeCommand(root, procDir, mountinfoPath, baselineFile string) string {
	roPython := poolReadonlyPythonPath
	rootPrefix := ""
	if root != "" {
		trimmed := strings.TrimRight(root, "/")
		rootPrefix = trimmed
		roPython = trimmed + poolReadonlyPythonPath
	}
	return strings.NewReplacer(
		"__POOL_ROOT__", rootPrefix,
		"__POOL_PROC__", procDir,
		"__POOL_MOUNTINFO__", mountinfoPath,
		"__POOL_BASELINE_FILE__", baselineFile,
		"__POOL_READONLY_PYTHON__", roPython,
		"__POOL_BASELINE_FUNCS__", poolBaselineFunctionsForRoot(root),
	).Replace(poolSanitizeScriptTemplate)
}

var poolSanitizeCommand = buildPoolSanitizeCommand("", "/proc", "/proc/self/mountinfo", poolBaselineFilePath)

func sandboxSanitizeCommand() string {
	return poolSanitizeCommand
}

type poolKeyLimit struct {
	waiters int
	turn    chan struct{}
	wake    chan struct{}
}

type poolLimiter struct {
	mu   sync.Mutex
	keys map[db.SandboxPoolKey]*poolKeyLimit
}

func (l *poolLimiter) join(key db.SandboxPoolKey) (*poolKeyLimit, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys == nil {
		l.keys = make(map[db.SandboxPoolKey]*poolKeyLimit)
	}
	st := l.keys[key]
	if st == nil {
		st = &poolKeyLimit{turn: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
		l.keys[key] = st
	}
	st.waiters++
	return st, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		st.waiters--
		if st.waiters == 0 {
			delete(l.keys, key)
		}
	}
}

func (l *poolLimiter) hasWaiters(key db.SandboxPoolKey) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.keys[key] != nil
}

func (l *poolLimiter) notifyReturned(key db.SandboxPoolKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st := l.keys[key]; st != nil {
		select {
		case st.wake <- struct{}{}:
		default:
		}
	}
}

func (l *poolLimiter) acquire(ctx context.Context, key db.SandboxPoolKey, try func() (db.SandboxPoolEntry, bool, error)) (db.SandboxPoolEntry, error) {
	st, leave := l.join(key)
	defer leave()
	select {
	case <-ctx.Done():
		return db.SandboxPoolEntry{}, ctx.Err()
	case st.turn <- struct{}{}:
	}
	defer func() { <-st.turn }()
	interval := poolWaitBaseInterval
	for ctx.Err() == nil {
		entry, ready, err := try()
		if err != nil || ready {
			return entry, err
		}
		timer := time.NewTimer(interval/2 + rand.N(interval/2+1))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-st.wake:
			timer.Stop()
			interval = poolWaitBaseInterval
		case <-timer.C:
			interval = min(interval*2, poolWaitMaxInterval)
		}
	}
	return db.SandboxPoolEntry{}, ctx.Err()
}

func (r *Runner) poolActiveCap() int {
	if capVal := r.cfg.SandboxLifecycle.PoolMaxActivePerEnv; capVal > 0 {
		return capVal
	}
	return max(r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv*5, poolDefaultActiveCap)
}

func (r *Runner) sandboxTimeout() time.Duration {
	if r != nil && r.cfg.E2B.SandboxTimeout > 0 {
		return r.cfg.E2B.SandboxTimeout
	}
	return 20 * time.Second
}

func (r *Runner) poolKeyForSandbox(ctx context.Context, sandbox db.EnvironmentSandbox) (db.SandboxPoolKey, bool) {
	if r == nil || r.db == nil || sandbox.PoolEntryUUID == nil || *sandbox.PoolEntryUUID == "" {
		return db.SandboxPoolKey{}, false
	}
	key, found, err := r.db.GetSandboxPoolKeyByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, *sandbox.PoolEntryUUID)
	return key, err == nil && found
}

func (r *Runner) hasPendingCreating(ctx context.Context, key db.SandboxPoolKey) bool {
	if r == nil || r.db == nil {
		return false
	}
	n, err := r.db.CountPendingCreatingSandboxesForKey(ctx, key)
	return err == nil && n > 0
}

func (r *Runner) hasActivePeerSessions(ctx context.Context, key db.SandboxPoolKey) bool {
	if r == nil || r.db == nil {
		return false
	}
	n, err := r.db.CountActivePeerSessionsForEnv(ctx, key.OrganizationUUID, key.WorkspaceUUID, key.EnvironmentUUID)
	return err == nil && n > 0
}

func (r *Runner) hasActivePoolWaiters(ctx context.Context, key db.SandboxPoolKey) bool {
	return r.pool.hasWaiters(key) || r.hasPendingCreating(ctx, key)
}

func (r *Runner) hasPoolReturnDemand(ctx context.Context, key db.SandboxPoolKey) bool {
	return r.hasActivePoolWaiters(ctx, key) || r.hasActivePeerSessions(ctx, key)
}

func (r *Runner) trimExcessIdleForKey(ctx context.Context, key db.SandboxPoolKey) {
	if r == nil || r.db == nil || r.provider == nil || key.EnvironmentUUID == "" || r.pool.hasWaiters(key) {
		return
	}
	trimCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
	defer cancel()
	victims, err := r.db.TrimExcessIdlePooledSandboxes(trimCtx, key, r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv)
	if err != nil {
		return
	}
	for _, victim := range victims {
		killCtx, killCancel := context.WithTimeout(context.WithoutCancel(trimCtx), poolKillTimeout)
		if r.provider.Kill(killCtx, victim.ProviderSandboxID) == nil {
			_ = r.db.MarkPoolSandboxDestroyedByProviderID(killCtx, victim.OrganizationUUID, victim.WorkspaceUUID, victim.ProviderSandboxID)
		}
		killCancel()
	}
}

func drainAndKillProviderSandbox(
	ctx context.Context,
	database *db.DB,
	provider SandboxKiller,
	record db.EnvironmentSandbox,
	providerSandboxID string,
) (bool, error) {
	pooled := record.PoolEntryUUID != nil && *record.PoolEntryUUID != ""
	if pooled {
		drained, err := database.MarkPoolSandboxDrainingForSandbox(ctx, record.OrganizationUUID, record.WorkspaceUUID, providerSandboxID, record.UUID)
		if err != nil {
			return false, err
		}
		if !drained {
			entry, found, err := database.GetSandboxPoolEntryByUUID(ctx, record.OrganizationUUID, record.WorkspaceUUID, *record.PoolEntryUUID)
			if err != nil {
				return false, err
			}
			if !found || entry.State != "draining" || entry.ProviderSandboxID != providerSandboxID {
				return false, nil
			}
		}
	}
	if err := provider.Kill(ctx, providerSandboxID); err != nil {
		return true, err
	}
	if pooled {
		_ = database.MarkPoolSandboxDestroyedByProviderID(ctx, record.OrganizationUUID, record.WorkspaceUUID, providerSandboxID)
	}
	return true, nil
}

type provisionedSandboxResult struct {
	providerSandboxID string
	reusedFromPool    bool
	leaseStartedAt    time.Time
	poolKey           db.SandboxPoolKey
}

func (r *Runner) tryPoolSlot(ctx context.Context, key db.SandboxPoolKey, sandboxUUID string) (db.SandboxPoolEntry, bool, error) {
	entry, hit, err := r.db.AcquirePooledSandbox(ctx, key, sandboxUUID)
	if err != nil || hit {
		return entry, hit, err
	}
	maxCreates := r.cfg.SandboxLifecycle.PoolMaxConcurrentCreates
	if maxCreates <= 0 {
		maxCreates = poolDefaultConcurrentCreates
	}
	reserved, paused, err := r.db.TryReservePoolCreate(ctx, key, sandboxUUID, r.poolActiveCap(), maxCreates)
	if err != nil || reserved {
		return db.SandboxPoolEntry{}, reserved, err
	}
	for _, candidate := range paused {
		if candidate.LeasedSandboxUUID == nil {
			continue
		}
		record := db.EnvironmentSandbox{OrganizationUUID: key.OrganizationUUID, WorkspaceUUID: key.WorkspaceUUID,
			UUID: *candidate.LeasedSandboxUUID, PoolEntryUUID: &candidate.UUID, ProviderSandboxID: &candidate.ProviderSandboxID}
		if claimed, err := r.destroyPoolSandbox(ctx, record, key, "pool_evicted"); err != nil || claimed {
			if claimed && err != nil {
				if r.logger != nil {
					r.logger.WarnContext(ctx, "evicted pool sandbox kill deferred to lifecycle sweep", "sandbox_id", record.UUID, "error", err)
				}
				return db.SandboxPoolEntry{}, false, nil
			}
			return db.SandboxPoolEntry{}, false, err
		}
	}
	return db.SandboxPoolEntry{}, false, nil
}

func (r *Runner) provisionOrAcquireProviderSandbox(
	ctx context.Context, record *db.EnvironmentSandbox, env db.Environment,
	work *db.EnvironmentWork, resolution e2bruntime.Resolution, poolable bool,
) (provisionedSandboxResult, error) {
	if !poolable || !r.cfg.SandboxLifecycle.PoolEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		if err := r.db.StartSandboxPreparation(ctx, *record); err != nil {
			return provisionedSandboxResult{}, err
		}
		createStartedAt := time.Now().UTC()
		sandbox, err := r.provider.Create(ctx, env, work, resolution)
		return provisionedSandboxResult{providerSandboxID: sandbox.ID, leaseStartedAt: createStartedAt}, err
	}
	key := r.poolKeyForWork(*work, env, resolution)
	for {
		entry, err := r.pool.acquire(ctx, key, func() (db.SandboxPoolEntry, bool, error) {
			return r.tryPoolSlot(ctx, key, record.UUID)
		})
		if err != nil {
			return provisionedSandboxResult{poolKey: key}, err
		}
		if entry.UUID == "" {
			defer r.notifyPoolReturned(key)
			res, createErr := r.createPooledSandbox(ctx, record, env, work, resolution, key)
			res.poolKey = key
			return res, createErr
		}
		renewStartedAt := time.Now().UTC()
		err = r.provider.SetTimeout(ctx, entry.ProviderSandboxID, r.sandboxTimeout())
		if err == nil {
			sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String("reused")))
			record.PoolEntryUUID = &entry.UUID
			return provisionedSandboxResult{providerSandboxID: entry.ProviderSandboxID, reusedFromPool: true, leaseStartedAt: renewStartedAt, poolKey: key}, nil
		}
		missing := errors.Is(err, sandboxruntime.ErrSandboxNotFound)
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		retireErr := r.db.RetireFailedPoolLeaseAndClearBinding(cleanupCtx, key.OrganizationUUID, key.WorkspaceUUID, entry.UUID, entry.ProviderSandboxID, record.UUID, missing)
		cancel()
		if retireErr == nil {
			r.notifyPoolReturned(key)
		}
		if !missing || retireErr != nil {
			return provisionedSandboxResult{poolKey: key}, errors.Join(err, retireErr)
		}
	}
}

func (r *Runner) createPooledSandbox(ctx context.Context, record *db.EnvironmentSandbox, env db.Environment, work *db.EnvironmentWork, resolution e2bruntime.Resolution, key db.SandboxPoolKey) (provisionedSandboxResult, error) {
	createStartedAt := time.Now().UTC()
	sandbox, err := r.provider.Create(ctx, env, work, preparePooledResolution(resolution, record.UUID))
	if err != nil {
		return provisionedSandboxResult{}, err
	}
	if sandbox.ID == "" {
		return provisionedSandboxResult{}, db.ErrInvalidState
	}
	entry, err := r.db.RegisterLeasedPoolSandbox(ctx, key, sandbox.ID, record.UUID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			latest, checkErr := r.db.GetEnvironmentSandboxByUUID(checkCtx, key.OrganizationUUID, key.WorkspaceUUID, record.UUID)
			checkCancel()
			if checkErr == nil && latest.ProviderSandboxID != nil && *latest.ProviderSandboxID == sandbox.ID && latest.PoolEntryUUID != nil && *latest.PoolEntryUUID != "" {
				record.PoolEntryUUID = latest.PoolEntryUUID
				sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String("created")))
				return provisionedSandboxResult{providerSandboxID: sandbox.ID, leaseStartedAt: createStartedAt}, nil
			}
		}
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
		defer cancel()
		if killErr := r.provider.Kill(killCtx, sandbox.ID); killErr != nil {
			if r.logger != nil {
				r.logger.WarnContext(killCtx, "kill unregistered pool sandbox", "sandbox_id", record.UUID, "provider_sandbox_id", sandbox.ID, "error", killErr)
			}
			drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if drainErr := r.db.RecordOrphanDrainingPoolSandbox(drainCtx, key, sandbox.ID); drainErr != nil && r.logger != nil {
				r.logger.WarnContext(drainCtx, "record unregistered pool sandbox for sweep", "sandbox_id", record.UUID, "provider_sandbox_id", sandbox.ID, "error", drainErr)
			}
			drainCancel()
		}
		return provisionedSandboxResult{}, err
	}
	record.PoolEntryUUID = &entry.UUID
	sandboxAttributionMetrics.Get().poolAcquires.Add(ctx, 1, metric.WithAttributes(telemetry.AttrOutcome.String("created")))
	return provisionedSandboxResult{providerSandboxID: sandbox.ID, leaseStartedAt: createStartedAt}, nil
}

func (r *Runner) recordPoolBaselineIfNeeded(ctx context.Context, record db.EnvironmentSandbox, providerSandboxID string, reusedFromPool bool) error {
	if reusedFromPool || record.PoolEntryUUID == nil || *record.PoolEntryUUID == "" || providerSandboxID == "" {
		return nil
	}
	return r.runSandboxCommand(ctx, providerSandboxID, writePoolBaselineCommand(), max(r.cfg.E2B.RequestTimeout, 30*time.Second))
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

const poolReturnedSubject = "oma.pool.returned"

func (r *Runner) subscribePoolReturns(ctx context.Context) func() {
	if !r.cfg.SandboxLifecycle.PoolEnabled || r.notifications == nil {
		return func() {}
	}
	sub, err := r.notifications.Subscribe(poolReturnedSubject, func(msg *nats.Msg) {
		var key db.SandboxPoolKey
		if json.Unmarshal(msg.Data, &key) == nil {
			r.pool.notifyReturned(key)
		}
	})
	if err != nil {
		r.logger.WarnContext(ctx, "subscribe to sandbox pool returns", "error", err)
		return func() {}
	}
	return func() { _ = sub.Unsubscribe() }
}

func (r *Runner) notifyPoolReturned(key db.SandboxPoolKey) {
	r.pool.notifyReturned(key)
	if r.notifications != nil {
		payload, _ := json.Marshal(key)
		r.publishNotification(poolReturnedSubject, payload, "sandbox pool return notification failed", "environment_id", key.EnvironmentUUID)
	}
}

func (r *Runner) NotifySandboxToolCallReady(sandboxUUID string) bool {
	if r == nil || sandboxUUID == "" {
		return false
	}
	return r.publishNotification("oma.sbx."+sandboxUUID+".ready", nil, "sandbox tool call ready notification failed", "sandbox_id", sandboxUUID)
}

func (r *Runner) QuiesceSessionSandbox(ctx context.Context, code db.CodeSession) error {
	if r == nil || !r.cfg.SandboxLifecycle.IdlePauseEnabled || r.cfg.EnvironmentRunner.AgentMode != "brain" {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	if r.cfg.SandboxLifecycle.DryRun {
		if r.logger != nil {
			r.logger.InfoContext(ctx, "sandbox idle pause skipped in dry run", "code_session_id", code.ExternalID)
		}
		return nil
	}
	sandbox, err := r.db.GetResumableEnvironmentSandboxForCodeSession(ctx, code.ExternalID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return nil
		}
		return err
	}
	if (sandbox.State != "running" && sandbox.State != "paused") || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return nil
	}
	providerID := *sandbox.ProviderSandboxID
	poolKey, hasPoolKey := r.poolKeyForSandbox(ctx, sandbox)
	if r.cfg.SandboxLifecycle.PoolEnabled && hasPoolKey && r.hasPoolReturnDemand(ctx, poolKey) {
		if released, err := r.releaseSandboxToPool(ctx, sandbox, poolKey); released || err != nil {
			return err
		}
	}
	if sandbox.State != "running" {
		if hasPoolKey {
			r.notifyPoolReturned(poolKey)
		}
		return nil
	}
	pauseCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	startedAt, prevLeaseExpiresAt, paused, err := r.db.TryPauseSandboxIfIdle(pauseCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !paused {
		return err
	}
	if r.publishNotification("oma.sbx."+sandbox.UUID+".paused", nil, "sandbox pause notification failed", "sandbox_id", sandbox.UUID) {
		flushCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_ = r.notifications.FlushWithContext(flushCtx)
		cancel()
	}
	sandbox.PhaseStartedAt = startedAt
	confirmed, pauseErr := r.pauseProviderWithRetry(pauseCtx, sandbox, providerID)
	if pauseErr != nil {
		return r.handleQuiescePauseFailure(ctx, sandbox, poolKey, providerID, startedAt, prevLeaseExpiresAt, pauseErr)
	}
	if !confirmed {
		return nil
	}
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	finished, err := r.db.FinishSandboxPause(finishCtx, sandbox)
	if err != nil {
		return err
	}
	if finished {
		recordSandboxPauseAction(ctx, "tool_quiescent")
	}
	if hasPoolKey {
		r.notifyPoolReturned(poolKey)
	}
	return nil
}

func (r *Runner) handleQuiescePauseFailure(ctx context.Context, sandbox db.EnvironmentSandbox, poolKey db.SandboxPoolKey, providerID string, startedAt time.Time, prevLeaseExpiresAt *time.Time, pauseErr error) error {
	if !errors.Is(pauseErr, sandboxruntime.ErrSandboxNotFound) {
		if r.logger != nil {
			r.logger.WarnContext(ctx, "pause sandbox failed transiently", "sandbox_id", sandbox.UUID, "provider_sandbox_id", providerID, "error", pauseErr)
		}
		restoreLease := prevLeaseExpiresAt
		if restoreLease == nil {
			fallback := startedAt.Add(r.sandboxTimeout())
			restoreLease = &fallback
		}
		finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer finish()
		_, _ = r.db.AbortSandboxPause(finishCtx, sandbox, restoreLease)
		return pauseErr
	}
	claimed, err := r.destroyPoolSandbox(ctx, sandbox, poolKey, "pause_failed")
	if err != nil {
		return errors.Join(pauseErr, err)
	}
	if claimed {
		return pauseErr
	}
	finishCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finish()
	_, _ = r.db.FinishSandboxPause(finishCtx, sandbox)
	return nil
}

func (r *Runner) pauseProviderWithRetry(ctx context.Context, sandbox db.EnvironmentSandbox, providerID string) (bool, error) {
	var lastErr error
	for attempt := 0; attempt <= len(pauseRetryDelays); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(pauseRetryDelays[attempt-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, ctx.Err()
			case <-timer.C:
			}
			latest, err := r.db.GetEnvironmentSandboxByUUID(ctx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
			if err != nil {
				return false, err
			}
			if !latest.PausePending || latest.State != "paused" || !latest.PhaseStartedAt.Equal(sandbox.PhaseStartedAt) {
				return false, nil
			}
		}
		err := r.provider.Pause(ctx, providerID)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, sandboxruntime.ErrSandboxNotFound) {
			return false, err
		}
		lastErr = err
	}
	return false, lastErr
}

func (r *Runner) ReleaseSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox) (bool, error) {
	if r == nil || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID == "" {
		return false, nil
	}
	key, ok := r.poolKeyForSandbox(ctx, sandbox)
	if !ok {
		return false, nil
	}
	return r.releaseSandboxToPool(ctx, sandbox, key)
}

func (r *Runner) releaseSandboxToPool(ctx context.Context, sandbox db.EnvironmentSandbox, poolKey db.SandboxPoolKey) (bool, error) {
	providerID := *sandbox.ProviderSandboxID
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(r.cfg.E2B.RequestTimeout*2, 60*time.Second))
	defer cancel()
	_, began, err := r.db.BeginSandboxPoolReturn(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID)
	if err != nil || !began {
		return false, err
	}
	ttl := r.sandboxTimeout()
	if sandbox.State != "running" || sandbox.LeaseExpiresAt == nil || sandbox.LeaseExpiresAt.Sub(time.Now()) < min(ttl/2, 15*time.Second) {
		if err := r.provider.SetTimeout(cleanupCtx, providerID, ttl); err != nil {
			r.destroyFailedPoolReturn(cleanupCtx, sandbox, poolKey, err)
			return true, nil
		}
	}
	if err := r.runSandboxCommand(cleanupCtx, providerID, sandboxSanitizeCommand(), max(r.cfg.E2B.RequestTimeout, 30*time.Second)); err != nil {
		r.destroyFailedPoolReturn(cleanupCtx, sandbox, poolKey, err)
		return true, nil
	}
	maxIdle := r.cfg.SandboxLifecycle.PoolMaxIdlePerEnv
	if r.hasActivePoolWaiters(cleanupCtx, poolKey) {
		maxIdle = -1
	}
	_, victims, ok, err := r.db.RetractAndReleaseSandboxToPool(cleanupCtx, sandbox.OrganizationUUID, sandbox.WorkspaceUUID, sandbox.UUID, maxIdle)
	if err != nil || !ok {
		r.destroyFailedPoolReturn(cleanupCtx, sandbox, poolKey, err)
		return err == nil, err
	}
	r.notifyPoolReturned(poolKey)
	recordSandboxPauseAction(cleanupCtx, "pool_return")
	for _, victim := range victims {
		killCtx, killCancel := context.WithTimeout(context.WithoutCancel(cleanupCtx), poolKillTimeout)
		if r.provider.Kill(killCtx, victim.ProviderSandboxID) == nil {
			_ = r.db.MarkPoolSandboxDestroyedByProviderID(killCtx, victim.OrganizationUUID, victim.WorkspaceUUID, victim.ProviderSandboxID)
		}
		killCancel()
	}
	return true, nil
}

func (r *Runner) destroyFailedPoolReturn(ctx context.Context, sandbox db.EnvironmentSandbox, key db.SandboxPoolKey, cause error) {
	_, err := r.destroyPoolSandbox(ctx, sandbox, key, "pool_sanitize_failed")
	r.logger.WarnContext(ctx, "sandbox pool return failed", "sandbox_id", sandbox.UUID, "error", errors.Join(cause, err))
}

func (r *Runner) destroyPoolSandbox(ctx context.Context, sandbox db.EnvironmentSandbox, key db.SandboxPoolKey, reason string) (bool, error) {
	killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolKillTimeout)
	defer cancel()
	claimed, err := r.db.BeginSandboxDestruction(killCtx, sandbox, reason)
	if err != nil || !claimed {
		return false, err
	}
	if sandbox.PoolEntryUUID != nil {
		defer r.notifyPoolReturned(key)
	}
	if err := r.provider.Kill(killCtx, *sandbox.ProviderSandboxID); err != nil {
		return true, err
	}
	return true, r.db.CompleteSandboxDestruction(killCtx, sandbox)
}
