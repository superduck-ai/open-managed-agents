package harnessworker

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

func TestHarnessLoopCountsOnlyClaimedDeliveries(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	var activity loopActivity
	first, second := deliveryLoop{activity: &activity}, deliveryLoop{activity: &activity}
	invalid := deliveryLoop{activity: &activity}
	invalid.finish(t.Context(), logger, errNeedsRedelivery)
	first.logClaim(t.Context(), logger)
	second.logClaim(t.Context(), logger)
	first.logClaim(t.Context(), logger)
	second.finish(t.Context(), logger, errNeedsRedelivery)
	first.finish(t.Context(), logger, nil)

	type record struct {
		Message string `json:"msg"`
		Active  *int   `json:"active_loops"`
		Result  string `json:"result"`
	}
	records := json.NewDecoder(strings.NewReader(output.String()))
	var rejected record
	if err := records.Decode(&rejected); err != nil || rejected.Active != nil || rejected.Message != "harness delivery could not start" {
		t.Fatalf("unclaimed delivery affected the count: %+v, %v", rejected, err)
	}
	for index, want := range []int{1, 2, 2, 1, 0} {
		var got record
		if err := records.Decode(&got); err != nil || got.Active == nil || *got.Active != want {
			t.Fatalf("record %d: %+v, %v, want active_loops=%d", index, got, err, want)
		}
		if index == 3 && got.Result != "redelivery" {
			t.Fatalf("redelivery logged as %+v", got)
		}
	}
}

type waitingDeliveryMessage struct {
	jetstream.Msg
	progress int
}

func (m *waitingDeliveryMessage) InProgress() error {
	m.progress++
	return nil
}

func TestWaitingDeliveryRenewsUntilCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(1)
		worker.deliverySlots <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		msg := &waitingDeliveryMessage{}
		result := make(chan bool, 1)
		go func() { result <- worker.reserveDelivery(ctx, msg, nil) }()
		synctest.Wait()
		time.Sleep(defaultWorkQueueAckWait + time.Millisecond)
		synctest.Wait()
		cancel()
		if <-result || len(worker.deliverySlots) != 1 {
			t.Fatal("cancelled waiter changed active delivery capacity")
		}
		if msg.progress != int(defaultWorkQueueAckWait/heartbeatPeriod) {
			t.Fatalf("waiting progress updates = %d", msg.progress)
		}
	})
}

func TestDeliveryLimitStopsPullingUntilHandlerReturns(t *testing.T) {
	queue := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	worker := New(nil, queue, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(1)
	session := uuid.NewString()
	subject := turnSubject(session, session)
	for range 3 {
		if _, err := queue.js.Publish(ctx, subject, []byte("turn")); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan int, 4)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.consume(ctx, 100*time.Millisecond, func(ctx context.Context, id int, msg jetstream.Msg, _ []byte) {
			started <- id
			select {
			case <-ctx.Done():
			case <-release:
				if err := msg.DoubleAck(ctx); err != nil {
					t.Error(err)
				}
			}
		})
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitHarnessDelivery(t, ctx, started)
	if _, err := queue.js.Publish(ctx, resumeSubject(session, session), []byte("resume")); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		t.Fatalf("delivery %d exceeded shared capacity", id)
	case <-time.After(250 * time.Millisecond):
	}
	infoConsumer, err := queue.js.Consumer(ctx, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	info, err := infoConsumer.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumPending != 2 || info.NumAckPending != 1 {
		t.Fatalf("saturated consumer pending=%d unacked=%d", info.NumPending, info.NumAckPending)
	}
	for range 3 {
		select {
		case release <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		waitHarnessDelivery(t, ctx, started)
	}
}

func TestHarnessServerKeepsOnePullOpenPerChannel(t *testing.T) {
	queue := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker := New(nil, queue, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Serve(ctx, time.Second, time.Second)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	turnsPolling, resumesPolling := 0, 0
	for turnsPolling < 5 || resumesPolling < 5 {
		select {
		case <-ctx.Done():
			t.Fatal("worker did not poll all shard consumers")
		case <-ticker.C:
		}
		for _, check := range []struct {
			name     string
			stream   string
			consumer string
			count    *int
		}{
			{"turns", TurnsStreamName, TurnsConsumerName, &turnsPolling},
			{"resumes", ResumesStreamName, ResumesConsumerName, &resumesPolling},
		} {
			consumer, err := queue.js.Consumer(ctx, check.stream, check.consumer)
			if err != nil {
				t.Fatal(err)
			}
			info, err := consumer.Info(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if info.NumWaiting > 1 {
				t.Fatalf("worker opened %d pull requests on %s while idle", info.NumWaiting, check.name)
			}
			if info.NumWaiting == 1 {
				*check.count++
			}
		}
	}
}

func TestHarnessConsumerStartsAllDeliveriesAcrossChannelsBeforeAnyFinish(t *testing.T) {
	queue := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const perChannel = 4
	const deliveryCount = perChannel * 2
	for range perChannel {
		sessionID := uuid.NewString()
		if _, err := queue.js.Publish(ctx, turnSubject(sessionID, sessionID), []byte("turn")); err != nil {
			t.Fatal(err)
		}
		if _, err := queue.js.Publish(ctx, resumeSubject(sessionID, sessionID), []byte("resume")); err != nil {
			t.Fatal(err)
		}
	}

	started := make(chan int, deliveryCount)
	release := make(chan struct{}, deliveryCount)
	results := make(chan error, deliveryCount)
	done := make(chan struct{})
	worker := New(nil, queue, slog.New(slog.DiscardHandler))
	go func() {
		defer close(done)
		worker.consume(ctx, time.Second, func(ctx context.Context, deliveryID int, message jetstream.Msg, _ []byte) {
			started <- deliveryID
			select {
			case <-release:
				results <- message.DoubleAck(ctx)
			case <-ctx.Done():
			}
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	seen := make(map[int]bool)
	for range deliveryCount {
		id := waitHarnessDelivery(t, ctx, started)
		if seen[id] {
			t.Fatalf("loop ID %d was reused", id)
		}
		seen[id] = true
	}
	for range deliveryCount {
		release <- struct{}{}
	}
	for range deliveryCount {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("consumer did not settle the deliveries")
		}
	}
}

func waitHarnessDelivery(t *testing.T, ctx context.Context, started <-chan int) int {
	t.Helper()
	select {
	case id := <-started:
		return id
	case <-ctx.Done():
		t.Fatal("consumer did not start a delivery")
		return 0
	}
}

type fakeMessagesConsumer struct {
	jetstream.Consumer
	open func() (jetstream.MessagesContext, error)
}

func (c *fakeMessagesConsumer) Messages(...jetstream.PullMessagesOpt) (jetstream.MessagesContext, error) {
	return c.open()
}

type fakeMessagesContext struct {
	next    func(context.Context) (jetstream.Msg, error)
	drained bool
	stopped bool
}

func (m *fakeMessagesContext) Next(opts ...jetstream.NextOpt) (jetstream.Msg, error) {
	return m.next(context.Background())
}

func (m *fakeMessagesContext) Stop() {
	m.stopped = true
}

func (m *fakeMessagesContext) Drain() {
	m.drained = true
}

type nakTrackingMessage struct {
	jetstream.Msg
	naks int
}

func (m *nakTrackingMessage) Nak() error {
	m.naks++
	return nil
}

func TestDrainIteratorNaksBufferedMessagesOnShutdown(t *testing.T) {
	worker := New(nil, nil, slog.New(slog.DiscardHandler))
	buffered := &nakTrackingMessage{}
	step := 0
	iter := &fakeMessagesContext{
		next: func(context.Context) (jetstream.Msg, error) {
			step++
			if step == 1 {
				return buffered, nil
			}
			return nil, jetstream.ErrMsgIteratorClosed
		},
	}
	worker.drainIterator(t.Context(), iter)
	if !iter.drained {
		t.Fatal("expected iterator to be drained")
	}
	if iter.stopped {
		t.Fatal("cleanly drained iterator should not fall back to Stop")
	}
	if buffered.naks != 1 {
		t.Fatalf("buffered message nak count = %d, want 1", buffered.naks)
	}
}

func TestPollerCancelsPromptlyBeforePullExpiry(t *testing.T) {
	queue := harnessTestQueue(t)
	ctx, cancel := context.WithCancel(t.Context())
	worker := New(nil, queue, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.consume(ctx, 30*time.Second, func(context.Context, int, jetstream.Msg, []byte) {})
	}()

	waitReadyCtx, cancelReady := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelReady()
	observer, err := queue.js.Consumer(waitReadyCtx, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	for {
		info, err := observer.Info(waitReadyCtx)
		if err != nil {
			t.Fatal(err)
		}
		if info.NumWaiting == 1 {
			break
		}
		select {
		case <-waitReadyCtx.Done():
			t.Fatal("poller did not open pull request")
		case <-time.After(10 * time.Millisecond):
		}
	}

	startedAt := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("poller did not stop promptly on context cancellation")
	}
	if elapsed := time.Since(startedAt); elapsed >= 3*time.Second {
		t.Fatalf("poller cancellation took %s", elapsed)
	}
}

func TestPollerRebuildsClosedIteratorAfterBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := New(nil, nil, slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var opens int
		delivered := make(chan jetstream.Msg, 1)
		secondMsg := &nakTrackingMessage{}
		consumer := &fakeMessagesConsumer{
			open: func() (jetstream.MessagesContext, error) {
				opens++
				if opens == 1 {
					return &fakeMessagesContext{
						next: func(context.Context) (jetstream.Msg, error) {
							return nil, jetstream.ErrMsgIteratorClosed
						},
					}, nil
				}
				sent := false
				return &fakeMessagesContext{
					next: func(context.Context) (jetstream.Msg, error) {
						if !sent {
							sent = true
							return secondMsg, nil
						}
						cancel()
						return nil, context.Canceled
					},
				}, nil
			},
		}

		var nextID atomic.Int64
		var deliveries sync.WaitGroup
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.runConsumerPoller(ctx, consumer, nil, 30*time.Second, 10*time.Second, &nextID, &deliveries, func(_ context.Context, _ int, msg jetstream.Msg, _ []byte) {
				delivered <- msg
			})
		}()

		synctest.Wait()
		time.Sleep(iteratorRetryBackoff)
		synctest.Wait()

		<-done
		deliveries.Wait()
		if opens != 2 {
			t.Fatalf("iterator open count = %d, want 2", opens)
		}
		select {
		case got := <-delivered:
			if got != secondMsg {
				t.Fatalf("unexpected delivered message: %v", got)
			}
		default:
			t.Fatal("expected delivery after iterator rebuild")
		}
	})
}

type contendedDelivery struct {
	jetstream.Msg
	permit    chan struct{}
	overtakes int
	fail      bool
}

func (m *contendedDelivery) InProgress() error {
	<-m.permit
	select {
	case m.permit <- struct{}{}:
		m.overtakes++
	default:
	}
	if m.fail {
		return jetstream.ErrMsgIteratorClosed
	}
	return nil
}

func TestGlobalDeliveryKeepsPositionDuringHeartbeat(t *testing.T) {
	for _, tc := range []struct {
		name          string
		resume, quota bool
	}{
		{"turn", false, false}, {"resume", true, false}, {"resumeQuota", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := New(nil, nil, nil).WithMaxConcurrentDeliveries(2)
				var quota chan struct{}
				if tc.resume {
					quota = w.resumesSlots
				}
				permit := w.deliverySlots
				if tc.quota {
					permit = quota
				}
				for range cap(permit) {
					permit <- struct{}{}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				msg := &contendedDelivery{permit: permit}
				result := make(chan bool, 1)
				go func() { result <- w.reserveDelivery(ctx, msg, quota) }()
				synctest.Wait()
				time.Sleep(heartbeatPeriod*4 + time.Millisecond)
				synctest.Wait()
				cancel()
				if !<-result || msg.overtakes != 0 {
					t.Fatalf("global waiter displaced by %d newer admissions", msg.overtakes)
				}
				<-w.deliverySlots
				if quota != nil {
					<-quota
				}
			})
		})
	}
}

func TestWaitingHeartbeatFailureReturnsBothPermits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := New(nil, nil, slog.New(slog.DiscardHandler)).WithMaxConcurrentDeliveries(2)
		w.deliverySlots <- struct{}{}
		w.deliverySlots <- struct{}{}
		msg := &contendedDelivery{permit: w.deliverySlots, fail: true}
		if w.reserveDelivery(t.Context(), msg, w.resumesSlots) || len(w.resumesSlots) != 0 || len(w.deliverySlots) != 1 {
			t.Fatalf("failed heartbeat left %d total and %d resume permits", len(w.deliverySlots), len(w.resumesSlots))
		}
	})
}

func TestRollingRestartHandsOffWaitingResume(t *testing.T) {
	q := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	oldCtx, stop := context.WithCancel(ctx)
	defer stop()
	w := New(nil, q, nil).WithMaxConcurrentDeliveries(2)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		w.consume(oldCtx, time.Second, func(context.Context, int, jetstream.Msg, []byte) { t.Error("old worker executed a blocked resume") })
	}()
	defer func() { stop(); <-stopped }()
	wait := func(ready func() bool) {
		t.Helper()
		for !ready() {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	observer, err := q.js.Consumer(ctx, ResumesStreamName, ResumesConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	wait(func() bool {
		info, err := observer.Info(ctx)
		return err == nil && info.NumWaiting == 1
	})
	w.deliverySlots <- struct{}{}
	w.deliverySlots <- struct{}{}
	session := uuid.NewString()
	if _, err := q.js.Publish(ctx, resumeSubject(session, session), []byte("waiting")); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return len(w.resumesSlots) == 1 })
	stop()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("old worker did not drain")
	}
	if len(w.resumesSlots) != 0 || len(w.deliverySlots) != 2 {
		t.Fatal("draining worker leaked or stole a permit")
	}
	successor := New(nil, q, nil).WithMaxConcurrentDeliveries(2)
	received := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		successor.consume(ctx, time.Second, func(ctx context.Context, _ int, msg jetstream.Msg, _ []byte) {
			meta, err := msg.Metadata()
			if err == nil && (meta.NumDelivered < 2 || string(msg.Data()) != "waiting") {
				t.Error("unexpected resume after handoff")
			}
			if err == nil {
				err = msg.DoubleAck(ctx)
			}
			received <- err
		})
	}()
	defer func() { cancel(); <-finished }()
	select {
	case err := <-received:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("waiting resume was not returned before AckWait")
	}
}
