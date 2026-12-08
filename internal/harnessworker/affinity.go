package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	AffinityShardCount       = 32
	WorkersKVBucketName      = "OMA_HARNESS_WORKERS"
	workerPresenceTTL        = 6 * time.Second
	workerHeartbeatInterval  = 2 * time.Second
	workerDeregisterDeadline = 2 * time.Second
)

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

func watchShardOwnership(
	ctx context.Context,
	kv jetstream.KeyValue,
	rawWorkerID string,
	logger *slog.Logger,
	onChange func([]int),
) {
	if kv == nil {
		onChange(allAffinityShards())
		<-ctx.Done()
		return
	}
	selfKey := sanitizeWorkerKVKey(rawWorkerID)
	defer deregisterWorkerPresence(kv, selfKey)

	var current []int
	apply := func(next []int) {
		if !slices.Equal(current, next) {
			current = slices.Clone(next)
			onChange(next)
		}
	}

	registered := false
	if _, err := kv.Put(ctx, selfKey, heartbeatPayload()); err != nil {
		if logger != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "harness worker presence registration failed; falling back to all shards", "worker_id", selfKey, "error", err)
		}
		apply(allAffinityShards())
	} else {
		registered = true
	}

	for ctx.Err() == nil {
		if !registered {
			if !waitHeartbeatTick(ctx) {
				return
			}
			if _, err := kv.Put(ctx, selfKey, heartbeatPayload()); err != nil {
				apply(allAffinityShards())
				continue
			}
		}

		watcher, err := kv.WatchAll(ctx)
		if err != nil {
			apply(refreshOwnedFromKeys(ctx, kv, selfKey))
			if !waitHeartbeatTick(ctx) {
				return
			}
			_, putErr := kv.Put(ctx, selfKey, heartbeatPayload())
			registered = putErr == nil
			if !registered {
				apply(allAffinityShards())
			}
			continue
		}

		registered = runWatchedMembershipLoop(ctx, kv, watcher, selfKey, apply)
		_ = watcher.Stop()
	}
}

func waitHeartbeatTick(ctx context.Context) bool {
	timer := time.NewTimer(workerHeartbeatInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func runWatchedMembershipLoop(
	ctx context.Context,
	kv jetstream.KeyValue,
	watcher jetstream.KeyWatcher,
	selfKey string,
	apply func([]int),
) bool {
	members := map[string]struct{}{selfKey: {}}
	initialSynced := false
	ticker := time.NewTicker(workerHeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return true
		case entry, ok := <-watcher.Updates():
			if !ok {
				return true
			}
			if entry == nil {
				initialSynced = true
				apply(ownedFromMemberSet(selfKey, members))
				continue
			}
			switch entry.Operation() {
			case jetstream.KeyValueDelete, jetstream.KeyValuePurge:
				if entry.Key() != selfKey {
					delete(members, entry.Key())
				}
			default:
				members[entry.Key()] = struct{}{}
			}
			if initialSynced {
				apply(ownedFromMemberSet(selfKey, members))
			}
		case <-ticker.C:
			if _, err := kv.Put(ctx, selfKey, heartbeatPayload()); err != nil {
				apply(allAffinityShards())
				return false
			}
			syncMemberMapFromKV(ctx, kv, selfKey, members)
			initialSynced = true
			apply(ownedFromMemberSet(selfKey, members))
		}
	}
}

func syncMemberMapFromKV(ctx context.Context, kv jetstream.KeyValue, selfKey string, members map[string]struct{}) {
	keys, err := kv.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return
	}
	clear(members)
	members[selfKey] = struct{}{}
	for _, k := range keys {
		if k != "" {
			members[k] = struct{}{}
		}
	}
}

func refreshOwnedFromKeys(ctx context.Context, kv jetstream.KeyValue, selfKey string) []int {
	keys, err := kv.Keys(ctx)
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
