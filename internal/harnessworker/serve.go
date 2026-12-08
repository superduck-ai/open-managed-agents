package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

func (w *Worker) Serve(ctx context.Context, wait, timeout time.Duration) {
	var activity loopActivity
	w.consume(ctx, wait, func(ctx context.Context, deliveryID int, message jetstream.Msg) {
		worker := *w
		worker.logger = w.logger.With("loop_id", deliveryID)
		loop := deliveryLoop{activity: &activity, id: deliveryID, status: w.status}
		err := worker.executeDelivery(ctx, message, timeout, &loop)
		loop.finish(ctx, worker.logger, err)
	})
}

func (w *Worker) consume(ctx context.Context, wait time.Duration, handle func(context.Context, int, jetstream.Msg)) {
	var deliveries sync.WaitGroup
	var nextID atomic.Int64
	defer deliveries.Wait()

	var pollers sync.WaitGroup
	var shardMu sync.Mutex
	activeShards := make(map[int]context.CancelFunc, AffinityShardCount)

	startConsumerPoller := func(pollerCtx context.Context, consumer jetstream.Consumer) {
		if consumer == nil {
			return
		}
		pollers.Go(func() {
			for pollerCtx.Err() == nil {
				message := w.nextDelivery(pollerCtx, consumer, wait)
				if message == nil {
					return
				}
				deliveryID := int(nextID.Add(1))
				deliveries.Go(func() {
					handle(ctx, deliveryID, message)
				})
			}
		})
	}

	if w.queue != nil {
		startConsumerPoller(ctx, w.queue.resumesLegacy)
		startConsumerPoller(ctx, w.queue.turnsLegacy)
	}

	stopAllShards := func() {
		shardMu.Lock()
		for shard, cancel := range activeShards {
			cancel()
			delete(activeShards, shard)
		}
		shardMu.Unlock()
	}

	applyOwnedShards := func(owned []int) {
		if ctx.Err() != nil {
			return
		}
		wanted := make(map[int]struct{}, len(owned))
		for _, shard := range owned {
			if shard >= 0 && shard < AffinityShardCount {
				wanted[shard] = struct{}{}
			}
		}
		shardMu.Lock()
		for shard, cancel := range activeShards {
			if _, keep := wanted[shard]; !keep {
				cancel()
				delete(activeShards, shard)
			}
		}
		for _, shard := range owned {
			if shard < 0 || shard >= AffinityShardCount {
				continue
			}
			if _, running := activeShards[shard]; running {
				continue
			}
			shardCtx, cancelShard := context.WithCancel(ctx)
			activeShards[shard] = cancelShard
			startConsumerPoller(shardCtx, w.queue.resumesShards[shard])
			startConsumerPoller(shardCtx, w.queue.turnsShards[shard])
		}
		shardMu.Unlock()
		w.status.SetOwnedShards(owned)
	}

	var kv jetstream.KeyValue
	if w.queue != nil {
		kv = w.queue.workersKV
	}
	watchShardOwnership(ctx, kv, w.workerID, w.logger, applyOwnedShards)
	stopAllShards()
	pollers.Wait()
}

func (w *Worker) nextDelivery(ctx context.Context, consumer jetstream.Consumer, wait time.Duration) jetstream.Msg {
	for ctx.Err() == nil {
		message, err := fetchConsumer(ctx, consumer, wait)
		if message != nil {
			return message
		}
		if err == nil || ctx.Err() != nil {
			continue
		}
		w.logger.WarnContext(ctx, "harness worker could not fetch input", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Second):
		}
	}
	return nil
}

type loopActivity struct {
	mu     sync.Mutex
	active int
}

type deliveryLoop struct {
	activity *loopActivity
	id       int
	status   *StatusTracker
	started  time.Time
}

func (l *deliveryLoop) logClaim(ctx context.Context, logger *slog.Logger, attrs ...slog.Attr) {
	if l != nil {
		l.activity.mu.Lock()
		if l.started.IsZero() {
			l.started = time.Now()
			l.activity.active++
		}
		attrs = append(attrs, slog.Int("active_loops", l.activity.active))
		l.activity.mu.Unlock()
		sessionID, turnID := extractClaimIdentifiers(attrs)
		l.status.RecordClaim(l.id, sessionID, turnID)
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "harness turn claimed", attrs...)
}

func extractClaimIdentifiers(attrs []slog.Attr) (string, string) {
	var sessionID, turnID string
	for _, attr := range attrs {
		switch attr.Key {
		case "session_id":
			sessionID = attr.Value.String()
		case "turn_id":
			turnID = attr.Value.String()
		}
	}
	return sessionID, turnID
}

func (l *deliveryLoop) finish(ctx context.Context, logger *slog.Logger, err error) {
	if l.started.IsZero() {
		if err != nil {
			logger.WarnContext(ctx, "harness delivery could not start", "error", err)
		}
		return
	}
	result, level := "finished", slog.LevelInfo
	if err != nil {
		result, level = "failed", slog.LevelWarn
		if errors.Is(err, errNeedsRedelivery) {
			result = "redelivery"
		}
	}
	l.activity.mu.Lock()
	l.activity.active--
	active := l.activity.active
	l.activity.mu.Unlock()
	l.status.RecordFinish(l.id)
	attrs := []slog.Attr{
		slog.Int("active_loops", active), slog.Int64("elapsed_ms", time.Since(l.started).Milliseconds()),
		slog.String("result", result),
	}
	if err != nil {
		attrs = append(attrs, slog.Any("error", err))
	}
	logger.LogAttrs(ctx, level, "harness loop finished", attrs...)
}
