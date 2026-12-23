package harnessworker

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
)

func (w *Worker) WithMaxConcurrentDeliveries(limit int) *Worker {
	if limit > 0 {
		w.deliverySlots = make(chan struct{}, limit)
		w.resumesSlots, w.continuationsSlots, w.resumeArbiter = newResumesQuota(limit)
	}
	return w
}

func newResumesQuotaSlots(limit int) chan struct{} {
	if limit < 2 {
		return nil
	}
	turnsReserve := (limit + 4) / 5
	resumesCap := max(1, limit-turnsReserve)
	return make(chan struct{}, resumesCap)
}

func newResumesQuota(limit int) (chan struct{}, chan struct{}, *resumeQuotaArbiter) {
	slots := newResumesQuotaSlots(limit)
	if slots == nil {
		return nil, nil, nil
	}
	return slots, make(chan struct{}), newResumeQuotaArbiter(slots)
}

func (w *Worker) isInteractiveQuota(quota chan struct{}) bool {
	return quota != nil && quota == w.continuationsSlots
}

func (w *Worker) tryAcquireResumeQuota(quota chan struct{}) bool {
	if quota == nil {
		return true
	}
	if w.resumeArbiter != nil && (quota == w.resumesSlots || quota == w.continuationsSlots) {
		return w.resumeArbiter.tryAcquire(w.isInteractiveQuota(quota))
	}
	select {
	case quota <- struct{}{}:
		return true
	default:
		return false
	}
}

func (w *Worker) acquireResumeQuota(ctx context.Context, quota chan struct{}, peek bool) bool {
	if quota == nil {
		return ctx.Err() == nil
	}
	if w.resumeArbiter != nil && (quota == w.resumesSlots || quota == w.continuationsSlots) {
		return w.resumeArbiter.acquire(ctx, w.isInteractiveQuota(quota), peek)
	}
	select {
	case <-ctx.Done():
		return false
	case quota <- struct{}{}:
		if peek {
			<-quota
		}
		return ctx.Err() == nil
	}
}

func (w *Worker) releaseResumeQuota(quota chan struct{}) {
	if quota == nil {
		return
	}
	if w.resumeArbiter != nil && (quota == w.resumesSlots || quota == w.continuationsSlots) {
		w.resumeArbiter.release(w.isInteractiveQuota(quota))
		return
	}
	<-quota
}

func (w *Worker) Serve(ctx context.Context, wait, timeout time.Duration) {
	ctx, cancel := context.WithCancel(ctx)
	var recovery sync.WaitGroup
	defer recovery.Wait()
	defer cancel()
	if w.database != nil {
		recovery.Go(func() { w.recoverTokenUsage(ctx) })
	}
	if w.leaseTracker != nil {
		recovery.Go(func() { w.leaseTracker.Run(ctx) })
	}
	if w.incarnation == "" {
		w.incarnation = uuid.NewString()
	}
	var activity loopActivity
	w.consume(ctx, wait, func(ctx context.Context, deliveryID int, message jetstream.Msg, directPayload []byte) {
		worker := *w
		worker.logger = w.logger.With("loop_id", deliveryID)
		loop := deliveryLoop{activity: &activity, id: deliveryID, status: w.status}
		var err error
		if message != nil {
			err = worker.executeDelivery(ctx, message, timeout, &loop)
		} else {
			err = worker.executeDirectDelivery(ctx, directPayload, timeout, &loop)
		}
		loop.finish(ctx, worker.logger, err)
	})
}

const (
	iteratorDrainTimeout = 2 * time.Second
	iteratorRetryBackoff = time.Second
)

func (w *Worker) WithDrainTimeout(timeout time.Duration) *Worker {
	w.drainTimeout = timeout
	return w
}

func deliveryContext(parent context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	if grace <= 0 {
		return context.WithCancel(parent)
	}
	detached := context.WithoutCancel(parent)
	var work context.Context
	var stop context.CancelFunc
	if deadline, ok := parent.Deadline(); ok {
		work, stop = context.WithDeadline(detached, deadline)
	} else {
		work, stop = context.WithCancel(detached)
	}
	work, expire := context.WithCancelCause(work)
	go func() {
		defer expire(nil)
		select {
		case <-work.Done():
			return
		case <-parent.Done():
		}
		defer stop()
		if parent.Err() == context.DeadlineExceeded {
			<-work.Done()
			return
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-work.Done():
		case <-timer.C:
			expire(codesessions.ErrHarnessDrainTimeout)
		}
	}()
	return work, stop
}

func (w *Worker) consume(ctx context.Context, wait time.Duration, handle func(context.Context, int, jetstream.Msg, []byte)) {
	if w.affinityState != nil {
		stopAffinity := w.affinityState.start(ctx)
		defer stopAffinity()
	}
	work, stop := deliveryContext(ctx, w.drainTimeout)
	defer stop()
	execute := func(_ context.Context, id int, msg jetstream.Msg, payload []byte) {
		handle(work, id, msg, payload)
	}
	var deliveries sync.WaitGroup
	var nextID atomic.Int64
	defer deliveries.Wait()

	pullExpiry, pullHeartbeat := globalPullTimings(wait)

	var admission sync.Mutex
	directSub := w.subscribeDirectDispatch(ctx, &admission, &nextID, &deliveries, execute)
	var pollers sync.WaitGroup
	startConsumerPoller := func(consumer jetstream.Consumer, quota chan struct{}) {
		if consumer == nil {
			return
		}
		pollers.Go(func() {
			w.runConsumerPoller(ctx, consumer, quota, pullExpiry, pullHeartbeat, &nextID, &deliveries, execute)
		})
	}

	if w.queue != nil {
		startConsumerPoller(w.queue.continuations, w.continuationsSlots)
		startConsumerPoller(w.queue.resumes, w.resumesSlots)
		startConsumerPoller(w.queue.turns, nil)
	}

	<-ctx.Done()
	if directSub != nil {
		admission.Lock()
		_ = directSub.Unsubscribe()
		admission.Unlock()
		if w.queue != nil && w.queue.conn != nil {
			_ = w.queue.conn.FlushTimeout(200 * time.Millisecond)
		}
	}
	pollers.Wait()
}

func (w *Worker) subscribeDirectDispatch(
	ctx context.Context,
	admission *sync.Mutex,
	nextID *atomic.Int64,
	deliveries *sync.WaitGroup,
	handle func(context.Context, int, jetstream.Msg, []byte),
) *nats.Subscription {
	if w.queue == nil || w.queue.conn == nil || w.workerID == "" || w.incarnation == "" {
		return nil
	}
	subject := directDispatchWildcardSubject(w.workerID, w.incarnation)
	sub, err := w.queue.conn.Subscribe(subject, func(msg *nats.Msg) {
		if ctx.Err() != nil {
			respondDirectStatus(msg, directStatusDraining)
			return
		}
		var quota chan struct{}
		switch {
		case strings.HasSuffix(msg.Subject, "."+directRouteContinuation):
			quota = w.continuationsSlots
		case strings.HasSuffix(msg.Subject, "."+directRouteResume):
			quota = w.resumesSlots
		}
		if !w.tryAcquireResumeQuota(quota) {
			respondDirectStatus(msg, directStatusBusy)
			return
		}
		select {
		case w.deliverySlots <- struct{}{}:
		default:
			w.releaseResumeQuota(quota)
			respondDirectStatus(msg, directStatusBusy)
			return
		}
		admission.Lock()
		defer admission.Unlock()
		if ctx.Err() != nil {
			w.releaseDelivery(quota)
			respondDirectStatus(msg, directStatusDraining)
			return
		}
		payload := append([]byte(nil), msg.Data...)
		respondDirectStatus(msg, directStatusAccepted)
		deliveryID := int(nextID.Add(1))
		deliveries.Go(func() {
			defer w.releaseDelivery(quota)
			handle(ctx, deliveryID, nil, payload)
		})
	})
	if err != nil {
		if w.logger != nil {
			w.logger.WarnContext(ctx, "harness worker could not subscribe direct dispatch", "subject", subject, "error", err)
		}
		return nil
	}
	if flushErr := w.queue.conn.FlushTimeout(2 * time.Second); flushErr != nil && w.logger != nil {
		w.logger.WarnContext(ctx, "harness worker direct dispatch flush failed", "subject", subject, "error", flushErr)
	}
	return sub
}

func (w *Worker) runConsumerPoller(
	ctx context.Context,
	consumer jetstream.Consumer,
	quota chan struct{},
	expiry time.Duration,
	heartbeat time.Duration,
	nextID *atomic.Int64,
	deliveries *sync.WaitGroup,
	handle func(context.Context, int, jetstream.Msg, []byte),
) {
	var iter jetstream.MessagesContext
	defer func() {
		w.drainIterator(ctx, iter)
	}()
	for ctx.Err() == nil {
		if !w.waitDeliveryCapacity(ctx, quota) {
			return
		}
		if iter == nil {
			var err error
			iter, err = openGlobalIterator(consumer, expiry, heartbeat)
			if err != nil {
				w.logger.WarnContext(ctx, "harness worker could not open consumer iterator", "error", err)
				if !waitIteratorRetry(ctx) {
					return
				}
				continue
			}
		}
		message, err := iter.Next(jetstream.NextContext(ctx))
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, jetstream.ErrNoHeartbeat) {
				w.logger.WarnContext(ctx, "harness worker missed consumer heartbeat", "error", err)
				continue
			}
			w.drainIterator(ctx, iter)
			iter = nil
			w.logger.WarnContext(ctx, "harness worker could not fetch input", "error", err)
			if !waitIteratorRetry(ctx) {
				return
			}
			continue
		}
		if !w.reserveDelivery(ctx, message, quota) {
			w.nakUnstartedDelivery(ctx, message)
			continue
		}
		deliveryID := int(nextID.Add(1))
		deliveries.Go(func() {
			defer w.releaseDelivery(quota)
			handle(ctx, deliveryID, message, nil)
		})
	}
}

func openGlobalIterator(consumer jetstream.Consumer, expiry, heartbeat time.Duration) (jetstream.MessagesContext, error) {
	opts := []jetstream.PullMessagesOpt{
		jetstream.PullMaxMessages(1),
		jetstream.PullExpiry(expiry),
	}
	if heartbeat > 0 {
		opts = append(opts, jetstream.PullHeartbeat(heartbeat))
	}
	return consumer.Messages(opts...)
}

func (w *Worker) waitDeliveryCapacity(ctx context.Context, quota chan struct{}) bool {
	if !w.acquireResumeQuota(ctx, quota, true) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case w.deliverySlots <- struct{}{}:
		<-w.deliverySlots
		return ctx.Err() == nil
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

func waitIteratorRetry(ctx context.Context) bool {
	timer := time.NewTimer(iteratorRetryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *Worker) reserveDelivery(ctx context.Context, message jetstream.Msg, quota chan struct{}) bool {
	if ctx.Err() != nil {
		return false
	}
	if !w.tryAcquireResumeQuota(quota) {
		return w.waitForDelivery(ctx, message, quota, false)
	}
	select {
	case w.deliverySlots <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		w.releaseDelivery(quota)
		return false
	default:
		return w.waitForDelivery(ctx, message, quota, true)
	}
}

func (w *Worker) releaseDelivery(quota chan struct{}) {
	w.releaseResumeQuota(quota)
	<-w.deliverySlots
}

func (w *Worker) waitForDelivery(ctx context.Context, message jetstream.Msg, quota chan struct{}, hasQuota bool) bool {
	waiting, cancel := context.WithCancel(ctx)
	defer cancel()
	acquired := make(chan bool, 1)
	go func() {
		if !hasQuota && !w.acquireResumeQuota(waiting, quota, false) {
			acquired <- false
			return
		}
		select {
		case <-waiting.Done():
			w.releaseResumeQuota(quota)
			acquired <- false
		case w.deliverySlots <- struct{}{}:
			acquired <- true
		}
	}()
	ticker := time.NewTicker(heartbeatPeriod)
	defer ticker.Stop()
	for {
		select {
		case ok := <-acquired:
			if ok && ctx.Err() != nil {
				w.releaseDelivery(quota)
				return false
			}
			return ok
		case <-ticker.C:
			if err := message.InProgress(); err != nil {
				cancel()
				if <-acquired {
					w.releaseDelivery(quota)
				}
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
