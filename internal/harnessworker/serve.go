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

func (w *Worker) WithMaxConcurrentDeliveries(limit int) *Worker {
	if limit > 0 {
		w.deliverySlots = make(chan struct{}, limit)
	}
	return w
}

func (w *Worker) Serve(ctx context.Context, wait, timeout time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	var recovery sync.WaitGroup
	defer recovery.Wait()
	defer cancel()
	if w.database != nil {
		recovery.Go(func() { w.recoverTokenUsage(ctx) })
	}
	var activity loopActivity
	w.consume(ctx, wait, func(ctx context.Context, deliveryID int, message jetstream.Msg) {
		worker := *w
		worker.logger = w.logger.With("loop_id", deliveryID)
		loop := deliveryLoop{activity: &activity, id: deliveryID, status: w.status}
		err := worker.executeDelivery(ctx, message, timeout, &loop)
		loop.finish(ctx, worker.logger, err)
	})
}

type shardPoller struct {
	cancel context.CancelFunc
	wg     *sync.WaitGroup
}

const (
	iteratorDrainTimeout = 2 * time.Second
	iteratorRetryBackoff = time.Second
)

func (w *Worker) consume(ctx context.Context, wait time.Duration, handle func(context.Context, int, jetstream.Msg)) {
	var deliveries sync.WaitGroup
	var nextID atomic.Int64
	defer deliveries.Wait()

	pullExpiry, pullHeartbeat := shardPullTimings(wait)

	var pollers sync.WaitGroup
	var shardMu sync.Mutex
	activeShards := make(map[int]*shardPoller, AffinityShardCount)

	startConsumerPoller := func(shardCtx context.Context, shardWG *sync.WaitGroup, consumer jetstream.Consumer) {
		if consumer == nil {
			return
		}
		if shardWG != nil {
			shardWG.Add(1)
		}
		pollers.Go(func() {
			if shardWG != nil {
				defer shardWG.Done()
			}
			w.runConsumerPoller(ctx, shardCtx, consumer, pullExpiry, pullHeartbeat, &nextID, &deliveries, handle)
		})
	}

	stopAllShards := func() {
		shardMu.Lock()
		for shard, poller := range activeShards {
			poller.cancel()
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
		var removed []*shardPoller
		shardMu.Lock()
		for shard, poller := range activeShards {
			if _, keep := wanted[shard]; !keep {
				poller.cancel()
				delete(activeShards, shard)
				removed = append(removed, poller)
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
			shardWG := &sync.WaitGroup{}
			activeShards[shard] = &shardPoller{cancel: cancelShard, wg: shardWG}
			startConsumerPoller(shardCtx, shardWG, w.queue.resumesShards[shard])
			startConsumerPoller(shardCtx, shardWG, w.queue.turnsShards[shard])
		}
		shardMu.Unlock()
		for _, poller := range removed {
			poller.wg.Wait()
		}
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

func (w *Worker) runConsumerPoller(
	ctx context.Context,
	shardCtx context.Context,
	consumer jetstream.Consumer,
	expiry time.Duration,
	heartbeat time.Duration,
	nextID *atomic.Int64,
	deliveries *sync.WaitGroup,
	handle func(context.Context, int, jetstream.Msg),
) {
	var iter jetstream.MessagesContext
	defer func() {
		w.drainIterator(ctx, iter)
	}()
	for ctx.Err() == nil && shardCtx.Err() == nil {
		if !w.waitDeliveryCapacity(shardCtx) {
			return
		}
		if iter == nil {
			var err error
			iter, err = openShardIterator(consumer, expiry, heartbeat)
			if err != nil {
				w.logger.WarnContext(ctx, "harness worker could not open consumer iterator", "error", err)
				if !waitIteratorRetry(ctx, shardCtx) {
					return
				}
				continue
			}
		}
		message, err := iter.Next(jetstream.NextContext(shardCtx))
		if err != nil {
			if ctx.Err() != nil || shardCtx.Err() != nil {
				return
			}
			if errors.Is(err, jetstream.ErrNoHeartbeat) {
				w.logger.WarnContext(ctx, "harness worker missed consumer heartbeat", "error", err)
				continue
			}
			w.drainIterator(ctx, iter)
			iter = nil
			w.logger.WarnContext(ctx, "harness worker could not fetch input", "error", err)
			if !waitIteratorRetry(ctx, shardCtx) {
				return
			}
			continue
		}
		if !w.reserveDelivery(shardCtx, message) {
			w.nakUnstartedDelivery(ctx, message)
			continue
		}
		deliveryID := int(nextID.Add(1))
		deliveries.Go(func() {
			defer func() { <-w.deliverySlots }()
			handle(ctx, deliveryID, message)
		})
	}
}

func openShardIterator(consumer jetstream.Consumer, expiry, heartbeat time.Duration) (jetstream.MessagesContext, error) {
	opts := []jetstream.PullMessagesOpt{
		jetstream.PullMaxMessages(1),
		jetstream.PullExpiry(expiry),
	}
	if heartbeat > 0 {
		opts = append(opts, jetstream.PullHeartbeat(heartbeat))
	}
	return consumer.Messages(opts...)
}

func (w *Worker) waitDeliveryCapacity(shardCtx context.Context) bool {
	select {
	case <-shardCtx.Done():
		return false
	case w.deliverySlots <- struct{}{}:
		<-w.deliverySlots
		return shardCtx.Err() == nil
	}
}

func (w *Worker) drainIterator(ctx context.Context, iter jetstream.MessagesContext) {
	if iter == nil {
		return
	}
	iter.Drain()
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iteratorDrainTimeout)
	defer cancel()
	for {
		message, err := iter.Next(jetstream.NextContext(drainCtx))
		if err != nil {
			if !errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				iter.Stop()
			}
			return
		}
		w.nakUnstartedDelivery(ctx, message)
	}
}

func (w *Worker) nakUnstartedDelivery(ctx context.Context, message jetstream.Msg) {
	if nakErr := message.Nak(); nakErr != nil {
		w.logger.WarnContext(ctx, "harness worker could not release unstarted delivery", "error", nakErr)
	}
}

func waitIteratorRetry(ctx, shardCtx context.Context) bool {
	timer := time.NewTimer(iteratorRetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-shardCtx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *Worker) reserveDelivery(ctx context.Context, message jetstream.Msg) bool {
	ticker := time.NewTicker(heartbeatPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case w.deliverySlots <- struct{}{}:
			if ctx.Err() != nil {
				<-w.deliverySlots
				return false
			}
			return true
		case <-ticker.C:
			if err := message.InProgress(); err != nil {
				w.logger.WarnContext(ctx, "harness worker could not extend waiting delivery", "error", err)
				return false
			}
		}
	}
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
