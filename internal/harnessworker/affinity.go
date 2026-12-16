package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	AffinityShardCount        = 32
	WorkersKVBucketName       = "OMA_HARNESS_WORKERS"
	workerPresenceTTL         = 10 * time.Second
	workerHeartbeatInterval   = 3 * time.Second
	workerMinHeartbeatWait    = 200 * time.Millisecond
	workerLimitMarkerTTL      = 30 * time.Second
	workerInitialSyncTimeout  = 3 * time.Second
	workerReconcileInterval   = 60 * time.Second
	workerHeartbeatJitter     = 0.1
	workerKVOpTimeout         = 2 * time.Second
	workerDeregisterDeadline  = 2 * time.Second
	minShardPullExpiry        = time.Second
	minShardPullHeartbeat     = 500 * time.Millisecond
	defaultShardPullExpiry    = 5 * time.Second
	maxShardPullExpiry        = 5 * time.Second
	defaultShardPullHeartbeat = 1500 * time.Millisecond
)

func shardPullTimings(wait time.Duration) (time.Duration, time.Duration) {
	expiry := wait
	if expiry <= 0 {
		expiry = defaultShardPullExpiry
	}
	if expiry < minShardPullExpiry {
		expiry = minShardPullExpiry
	}
	if expiry > maxShardPullExpiry {
		expiry = maxShardPullExpiry
	}
	heartbeat := min(defaultShardPullHeartbeat, expiry/3)
	if heartbeat < minShardPullHeartbeat {
		heartbeat = minShardPullHeartbeat
	}
	return expiry, heartbeat
}

func SessionShard(sessionUUID string) int {
	return int(xxhash.Sum64String(sessionUUID) % AffinityShardCount)
}

func sanitizeWorkerKVKey(raw string) string {
	if raw == "" {
		return "worker-" + uuid.NewString()
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.'
		if valid {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "worker-" + uuid.NewString()
	}
	return out
}

func rendezvousScore(shard int, workerKey string) uint64 {
	var buf [128]byte
	b := strconv.AppendInt(buf[:0], int64(shard), 10)
	b = append(b, ':')
	b = append(b, workerKey...)
	return xxhash.Sum64(b)
}

func ComputeOwnedShards(selfKey string, members []string) []int {
	if selfKey == "" {
		return allAffinityShards()
	}
	seen := make(map[string]struct{}, len(members)+1)
	seen[selfKey] = struct{}{}
	unique := make([]string, 0, len(members)+1)
	unique = append(unique, selfKey)
	for _, m := range members {
		if m == "" {
			continue
		}
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			unique = append(unique, m)
		}
	}
	if len(unique) <= 1 {
		return allAffinityShards()
	}
	slices.Sort(unique)
	owned := make([]int, 0, AffinityShardCount/len(unique)+2)
	for shard := range AffinityShardCount {
		bestWorker := unique[0]
		bestScore := rendezvousScore(shard, bestWorker)
		for _, candidate := range unique[1:] {
			score := rendezvousScore(shard, candidate)
			if score > bestScore {
				bestScore = score
				bestWorker = candidate
			}
		}
		if bestWorker == selfKey {
			owned = append(owned, shard)
		}
	}
	return owned
}

func allAffinityShards() []int {
	shards := make([]int, AffinityShardCount)
	for i := range AffinityShardCount {
		shards[i] = i
	}
	return shards
}

func heartbeatPayload() []byte {
	return []byte(strconv.FormatInt(time.Now().UnixMilli(), 10))
}

type presenceOptions struct {
	heartbeatInterval  time.Duration
	initialSyncTimeout time.Duration
	reconcileInterval  time.Duration
	jitter             float64
	kvOpTimeout        time.Duration
}

func defaultPresenceOptions() presenceOptions {
	return presenceOptions{
		heartbeatInterval:  workerHeartbeatInterval,
		initialSyncTimeout: workerInitialSyncTimeout,
		reconcileInterval:  workerReconcileInterval,
		jitter:             workerHeartbeatJitter,
		kvOpTimeout:        workerKVOpTimeout,
	}
}

func jitteredDuration(base time.Duration, fraction float64) time.Duration {
	if base <= 0 || fraction <= 0 {
		return base
	}
	factor := 1 + (rand.Float64()*2-1)*fraction
	d := time.Duration(float64(base) * factor)
	if d <= 0 {
		return base
	}
	return d
}

func updateMembership(members map[string]struct{}, selfKey string, entry jetstream.KeyValueEntry) bool {
	key := entry.Key()
	if key == "" || key == selfKey {
		return false
	}
	_, exists := members[key]
	switch entry.Operation() {
	case jetstream.KeyValueDelete, jetstream.KeyValuePurge:
		if !exists {
			return false
		}
		delete(members, key)
	default:
		if exists {
			return false
		}
		members[key] = struct{}{}
	}
	return true
}

func reconcileMemberSet(members map[string]struct{}, selfKey string, keys []string) bool {
	next := make(map[string]struct{}, len(keys)+1)
	next[selfKey] = struct{}{}
	for _, k := range keys {
		if k != "" {
			next[k] = struct{}{}
		}
	}
	if maps.Equal(members, next) {
		return false
	}
	clear(members)
	maps.Copy(members, next)
	return true
}

func putWorkerPresence(ctx context.Context, kv jetstream.KeyValue, selfKey string, timeout time.Duration) error {
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := kv.Put(opCtx, selfKey, heartbeatPayload())
	return err
}

func sendHeartbeatStatus(ch chan bool, healthy bool) {
	select {
	case ch <- healthy:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- healthy:
		default:
		}
	}
}

func resetTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

func nextHeartbeatWait(target, elapsed time.Duration) time.Duration {
	minWait := min(workerMinHeartbeatWait, target)
	if remaining := target - elapsed; remaining > minWait {
		return remaining
	}
	return minWait
}

func runWorkerHeartbeatLoop(
	ctx context.Context,
	kv jetstream.KeyValue,
	selfKey string,
	initialHealthy bool,
	opts presenceOptions,
	statusCh chan bool,
) {
	healthy := initialHealthy
	timer := time.NewTimer(jitteredDuration(opts.heartbeatInterval, opts.jitter))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			startedAt := time.Now()
			nextHealthy := putWorkerPresence(ctx, kv, selfKey, opts.kvOpTimeout) == nil
			if ctx.Err() != nil {
				return
			}
			if nextHealthy != healthy {
				healthy = nextHealthy
				sendHeartbeatStatus(statusCh, healthy)
			}
			target := jitteredDuration(opts.heartbeatInterval, opts.jitter)
			timer.Reset(nextHeartbeatWait(target, time.Since(startedAt)))
		}
	}
}

func watchShardOwnership(
	ctx context.Context,
	kv jetstream.KeyValue,
	rawWorkerID string,
	logger *slog.Logger,
	onChange func([]int),
) {
	watchShardOwnershipWithOptions(ctx, kv, rawWorkerID, logger, onChange, defaultPresenceOptions())
}

func watchShardOwnershipWithOptions(
	ctx context.Context,
	kv jetstream.KeyValue,
	rawWorkerID string,
	logger *slog.Logger,
	onChange func([]int),
	opts presenceOptions,
) {
	if kv == nil {
		onChange(allAffinityShards())
		<-ctx.Done()
		return
	}
	if opts.initialSyncTimeout <= 0 {
		opts.initialSyncTimeout = workerInitialSyncTimeout
	}
	selfKey := sanitizeWorkerKVKey(rawWorkerID)
	deregister := sync.OnceFunc(func() { deregisterWorkerPresence(kv, selfKey) })

	var current []int
	apply := func(next []int) {
		if !slices.Equal(current, next) {
			current = slices.Clone(next)
			onChange(next)
		}
	}

	degraded := false
	if err := putWorkerPresence(ctx, kv, selfKey, opts.kvOpTimeout); err != nil {
		if logger != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "harness worker presence registration failed; falling back to all shards", "worker_id", selfKey, "error", err)
		}
		degraded = true
		apply(allAffinityShards())
	}

	initialHealthy := !degraded
	hbCtx, stopHeartbeat := context.WithCancel(ctx)
	hbStatusCh := make(chan bool, 1)
	var hbWG sync.WaitGroup
	hbWG.Go(func() {
		runWorkerHeartbeatLoop(hbCtx, kv, selfKey, initialHealthy, opts, hbStatusCh)
	})
	shutdownHeartbeatAndDeregister := func() {
		stopHeartbeat()
		hbWG.Wait()
		deregister()
	}
	defer shutdownHeartbeatAndDeregister()

	for ctx.Err() == nil {
		watcher, err := kv.WatchAll(ctx, jetstream.MetaOnly())
		if err != nil {
			if !degraded {
				apply(refreshOwnedFromKeys(ctx, kv, selfKey, opts.kvOpTimeout))
			}
			degraded = waitRetryWatch(ctx, selfKey, logger, opts, degraded, hbStatusCh, apply)
			continue
		}

		degraded = runWatchedMembershipLoop(ctx, kv, watcher, selfKey, logger, degraded, opts, hbStatusCh, apply)
		if ctx.Err() != nil {
			shutdownHeartbeatAndDeregister()
		}
		_ = watcher.Stop()
	}
}

func waitRetryWatch(
	ctx context.Context,
	selfKey string,
	logger *slog.Logger,
	opts presenceOptions,
	degraded bool,
	hbStatusCh <-chan bool,
	apply func([]int),
) bool {
	timer := time.NewTimer(jitteredDuration(opts.heartbeatInterval, opts.jitter))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return degraded
	case healthy := <-hbStatusCh:
		if !healthy {
			if !degraded && logger != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "harness worker heartbeat failed; falling back to all shards", "worker_id", selfKey)
			}
			apply(allAffinityShards())
			return true
		}
		if degraded && logger != nil && ctx.Err() == nil {
			logger.InfoContext(ctx, "harness worker heartbeat recovered; resuming shard affinity", "worker_id", selfKey)
		}
		return false
	case <-timer.C:
		return degraded
	}
}

func runWatchedMembershipLoop(
	ctx context.Context,
	kv jetstream.KeyValue,
	watcher jetstream.KeyWatcher,
	selfKey string,
	logger *slog.Logger,
	degraded bool,
	opts presenceOptions,
	hbStatusCh <-chan bool,
	apply func([]int),
) bool {
	members := map[string]struct{}{selfKey: {}}
	initialSynced := false
	reconcileTimer := time.NewTimer(opts.initialSyncTimeout)
	defer reconcileTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return degraded
		case healthy := <-hbStatusCh:
			degraded = handleHeartbeatStatus(ctx, kv, selfKey, logger, members, degraded, healthy, initialSynced, opts.kvOpTimeout, apply)
		case entry, ok := <-watcher.Updates():
			if !ok {
				if logger != nil && ctx.Err() == nil {
					logger.WarnContext(ctx, "harness worker membership watch closed; reconnecting", "worker_id", selfKey)
				}
				return degraded
			}
			if entry == nil {
				initialSynced = true
				resetTimer(reconcileTimer, jitteredDuration(opts.reconcileInterval, opts.jitter))
				if !degraded {
					apply(ownedFromMemberSet(selfKey, members))
				}
				continue
			}
			if updateMembership(members, selfKey, entry) && initialSynced && !degraded {
				apply(ownedFromMemberSet(selfKey, members))
			}
		case <-reconcileTimer.C:
			changed, ok := reconcileFromKV(ctx, kv, selfKey, members, opts.kvOpTimeout)
			if !initialSynced && !ok {
				if logger != nil && ctx.Err() == nil {
					logger.WarnContext(ctx, "harness worker initial membership sync timed out; reconnecting watch", "worker_id", selfKey)
				}
				return degraded
			}
			if ok {
				if initialSynced && changed && logger != nil && ctx.Err() == nil {
					logger.InfoContext(ctx, "harness worker membership reconciled drift", "worker_id", selfKey, "member_count", len(members))
				}
				if changed || !initialSynced {
					initialSynced = true
					if !degraded {
						apply(ownedFromMemberSet(selfKey, members))
					}
				}
			}
			reconcileTimer.Reset(jitteredDuration(opts.reconcileInterval, opts.jitter))
		}
	}
}

func handleHeartbeatStatus(
	ctx context.Context,
	kv jetstream.KeyValue,
	selfKey string,
	logger *slog.Logger,
	members map[string]struct{},
	degraded bool,
	healthy bool,
	initialSynced bool,
	timeout time.Duration,
	apply func([]int),
) bool {
	if !healthy {
		if !degraded && logger != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "harness worker heartbeat failed; falling back to all shards", "worker_id", selfKey)
		}
		apply(allAffinityShards())
		return true
	}
	if !degraded {
		return false
	}
	if logger != nil && ctx.Err() == nil {
		logger.InfoContext(ctx, "harness worker heartbeat recovered; resuming shard affinity", "worker_id", selfKey)
	}
	_, ok := reconcileFromKV(ctx, kv, selfKey, members, timeout)
	if initialSynced || ok {
		apply(ownedFromMemberSet(selfKey, members))
	}
	return false
}

func reconcileFromKV(
	ctx context.Context,
	kv jetstream.KeyValue,
	selfKey string,
	members map[string]struct{},
	timeout time.Duration,
) (bool, bool) {
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	keys, err := kv.Keys(opCtx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return reconcileMemberSet(members, selfKey, nil), true
		}
		return false, false
	}
	return reconcileMemberSet(members, selfKey, keys), true
}

func refreshOwnedFromKeys(ctx context.Context, kv jetstream.KeyValue, selfKey string, timeout time.Duration) []int {
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	keys, err := kv.Keys(opCtx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return allAffinityShards()
	}
	return ComputeOwnedShards(selfKey, keys)
}

func ownedFromMemberSet(selfKey string, members map[string]struct{}) []int {
	list := make([]string, 0, len(members))
	for k := range members {
		list = append(list, k)
	}
	return ComputeOwnedShards(selfKey, list)
}

func deregisterWorkerPresence(kv jetstream.KeyValue, selfKey string) {
	if kv == nil || selfKey == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), workerDeregisterDeadline)
	defer cancel()
	_ = kv.Delete(ctx, selfKey)
}
