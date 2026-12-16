package harnessworker

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestComputeOwnedShardsFullDisjointCoverageAndMinimalMovement(t *testing.T) {
	members3 := []string{"worker-1", "worker-2", "worker-3"}
	owner3 := verifyDisjointShardPartition(t, members3)

	for _, id := range members3 {
		shards := ComputeOwnedShards(id, members3)
		if len(shards) < 5 || len(shards) > 20 {
			t.Fatalf("worker %s owned unbalanced shard count %d: %v", id, len(shards), shards)
		}
	}

	members4 := []string{"worker-1", "worker-2", "worker-3", "worker-4"}
	owner4 := verifyDisjointShardPartition(t, members4)
	movedUp := 0
	for shard := range AffinityShardCount {
		if owner3[shard] != owner4[shard] {
			if owner4[shard] != "worker-4" {
				t.Fatalf("shard %d moved between existing workers (%s -> %s) on scale-up", shard, owner3[shard], owner4[shard])
			}
			movedUp++
		}
	}
	if movedUp == 0 || movedUp > 16 {
		t.Fatalf("unexpected shard movement count on 3->4 scale-up: %d", movedUp)
	}

	members2 := []string{"worker-1", "worker-3"}
	owner2 := verifyDisjointShardPartition(t, members2)
	for shard := range AffinityShardCount {
		if owner3[shard] != "worker-2" && owner2[shard] != owner3[shard] {
			t.Fatalf("shard %d owned by surviving %s moved to %s when worker-2 left", shard, owner3[shard], owner2[shard])
		}
	}
}

func verifyDisjointShardPartition(t *testing.T, members []string) map[int]string {
	t.Helper()
	owners := make(map[int]string, AffinityShardCount)
	for _, member := range members {
		for _, shard := range ComputeOwnedShards(member, members) {
			if prev, exists := owners[shard]; exists {
				t.Fatalf("shard %d double-owned by %s and %s", shard, prev, member)
			}
			owners[shard] = member
		}
	}
	if len(owners) != AffinityShardCount {
		t.Fatalf("owned shard count = %d, want %d", len(owners), AffinityShardCount)
	}
	return owners
}

func TestSessionShardCoLocatesRootAndSubagentThreads(t *testing.T) {
	for range 16 {
		sessionUUID := uuid.NewString()
		childA := uuid.NewString()
		childB := uuid.NewString()
		wantToken := shardToken(SessionShard(sessionUUID))
		for _, subj := range []string{
			turnSubject(sessionUUID, sessionUUID),
			turnSubject(sessionUUID, childA),
			resumeSubject(sessionUUID, sessionUUID),
			resumeSubject(sessionUUID, childB),
		} {
			if !slices.Contains([]string{
				turnsSubjectPrefix + wantToken + "." + sessionUUID + "." + sessionUUID,
				turnsSubjectPrefix + wantToken + "." + sessionUUID + "." + childA,
				resumesSubjectPrefix + wantToken + "." + sessionUUID + "." + sessionUUID,
				resumesSubjectPrefix + wantToken + "." + sessionUUID + "." + childB,
			}, subj) {
				t.Fatalf("unexpected sharded subject %q for session %s", subj, sessionUUID)
			}
		}
	}
}

func TestMultiWorkerAffinityRoutingAndGracefulFailover(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}

	pubConn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pubConn.Close)
	pubQueue, err := Provision(t.Context(), pubConn, 1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancelAll := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancelAll()

	workerIDs := []string{"worker-1", "worker-2", "worker-3"}
	workerCancels := make([]context.CancelFunc, len(workerIDs))
	workerDones := make([]chan struct{}, len(workerIDs))
	trackers := make([]*StatusTracker, len(workerIDs))

	var recordMu sync.Mutex
	handledBy := make(map[string]string)
	handledCh := make(chan string, 64)

	stateDir := t.TempDir()
	for i, wid := range workerIDs {
		wConn, connErr := nats.Connect(server.ClientURL())
		if connErr != nil {
			t.Fatal(connErr)
		}
		t.Cleanup(wConn.Close)
		wQueue, bindErr := Bind(ctx, wConn)
		if bindErr != nil {
			t.Fatal(bindErr)
		}
		tracker := NewStatusTracker(fmt.Sprintf("%s/%s.json", stateDir, wid), 1000+i, i+1)
		tracker.MarkReady(wid, "")
		trackers[i] = tracker

		wCtx, wCancel := context.WithCancel(ctx)
		workerCancels[i] = wCancel
		done := make(chan struct{})
		workerDones[i] = done

		worker := New(nil, wQueue, slog.New(slog.DiscardHandler)).WithWorkerID(wid)
		worker.SetStatusTracker(tracker)
		workerName := wid
		go func() {
			defer close(done)
			worker.consume(wCtx, 250*time.Millisecond, func(c context.Context, _ int, msg jetstream.Msg) {
				env, decErr := decodeDelivery(msg.Data())
				if decErr == nil {
					recordMu.Lock()
					handledBy[msg.Headers().Get(jetstream.MsgIDHeader)] = workerName
					recordMu.Unlock()
					_ = msg.DoubleAck(c)
					handledCh <- env.Turn.SessionUUID
				}
			})
		}()
	}
	t.Cleanup(func() {
		for i, c := range workerCancels {
			c()
			<-workerDones[i]
		}
	})

	waitForDisjointOwnership(t, ctx, trackers, AffinityShardCount)

	var victimSession string
	sessions := make([]string, 0, 6)
	for len(sessions) < 6 || victimSession == "" {
		candidate := uuid.NewString()
		expectedOwner := expectedSessionOwner(candidate, workerIDs)
		if expectedOwner == "worker-2" && victimSession == "" {
			victimSession = candidate
		}
		if len(sessions) < 6 {
			sessions = append(sessions, candidate)
		}
	}
	if !slices.Contains(sessions, victimSession) {
		sessions[0] = victimSession
	}

	var sentMsgIDs []string
	var msgSessionPairs [][2]string
	for _, sid := range sessions {
		sender := pubQueue.InputSender(db.Session{
			UUID:             sid,
			OrganizationUUID: uuid.NewString(),
			WorkspaceUUID:    uuid.NewString(),
		})
		turnID := uuid.NewString()
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(sid),
			Content: cloudharness.UserMessage{Text: "root turn"},
		}, turnID); err != nil {
			t.Fatal(err)
		}
		sentMsgIDs = append(sentMsgIDs, turnID)
		msgSessionPairs = append(msgSessionPairs, [2]string{turnID, sid})

		childThread := uuid.NewString()
		childTurnID := uuid.NewString()
		if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
			GroupID: cloudharness.ThreadID(childThread),
			Content: cloudharness.UserMessage{Text: "child turn"},
		}, childTurnID); err != nil {
			t.Fatal(err)
		}
		sentMsgIDs = append(sentMsgIDs, childTurnID)
		msgSessionPairs = append(msgSessionPairs, [2]string{childTurnID, sid})
	}

	for range len(sentMsgIDs) {
		select {
		case <-handledCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for sharded deliveries")
		}
	}

	recordMu.Lock()
	for _, pair := range msgSessionPairs {
		gotWorker := handledBy[pair[0]]
		wantWorker := expectedSessionOwner(pair[1], workerIDs)
		if gotWorker != wantWorker {
			recordMu.Unlock()
			t.Fatalf("session %s delivery %s routed to %s, want affinity owner %s", pair[1], pair[0], gotWorker, wantWorker)
		}
	}
	recordMu.Unlock()

	workerCancels[1]()
	<-workerDones[1]

	survivingTrackers := []*StatusTracker{trackers[0], trackers[2]}
	waitForDisjointOwnership(t, ctx, survivingTrackers, AffinityShardCount)

	failoverTurnID := uuid.NewString()
	victimSender := pubQueue.InputSender(db.Session{
		UUID:             victimSession,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	})
	if err := victimSender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(victimSession),
		Content: cloudharness.UserMessage{Text: "after worker-2 graceful stop"},
	}, failoverTurnID); err != nil {
		t.Fatal(err)
	}

	select {
	case <-handledCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for failover delivery after worker-2 stopped")
	}

	recordMu.Lock()
	failoverOwner := handledBy[failoverTurnID]
	recordMu.Unlock()
	wantFailoverOwner := expectedSessionOwner(victimSession, []string{"worker-1", "worker-3"})
	if failoverOwner != wantFailoverOwner {
		t.Fatalf("failover routed victim session to %q, want %q", failoverOwner, wantFailoverOwner)
	}
}

func TestShardPullTimingsDefaultsAndBounds(t *testing.T) {
	expiry, heartbeat := shardPullTimings(0)
	if expiry != defaultShardPullExpiry || heartbeat != defaultShardPullHeartbeat {
		t.Fatalf("shardPullTimings(0) = (%s, %s), want (%s, %s)", expiry, heartbeat, defaultShardPullExpiry, defaultShardPullHeartbeat)
	}
	expiry, heartbeat = shardPullTimings(30 * time.Second)
	if expiry != maxShardPullExpiry || heartbeat != defaultShardPullHeartbeat {
		t.Fatalf("shardPullTimings(30s) = (%s, %s), want (%s, %s)", expiry, heartbeat, maxShardPullExpiry, defaultShardPullHeartbeat)
	}
	expiry, heartbeat = shardPullTimings(3 * time.Second)
	if expiry != 3*time.Second || heartbeat != time.Second || heartbeat > expiry/2 {
		t.Fatalf("shardPullTimings(3s) = (%s, %s), want (3s, 1s)", expiry, heartbeat)
	}
	expiry, heartbeat = shardPullTimings(100 * time.Millisecond)
	if expiry != time.Second || heartbeat != 500*time.Millisecond {
		t.Fatalf("shardPullTimings(100ms) = (%s, %s), want (1s, 500ms)", expiry, heartbeat)
	}
}

func TestHarnessWorkerTimingInvariants(t *testing.T) {
	if !(heartbeatPeriod < defaultWorkQueueAckWait && defaultWorkQueueAckWait < TurnLeaseDuration) {
		t.Fatalf("invalid timing ordering: heartbeat=%s ackWait=%s lease=%s", heartbeatPeriod, defaultWorkQueueAckWait, TurnLeaseDuration)
	}
	if workerPresenceTTL >= defaultWorkQueueAckWait {
		t.Fatalf("workerPresenceTTL %s must be below defaultWorkQueueAckWait %s", workerPresenceTTL, defaultWorkQueueAckWait)
	}
	jitter := workerHeartbeatJitter
	maxHeartbeat := time.Duration(float64(workerHeartbeatInterval) * (1 + jitter))
	if maxShardPullExpiry >= workerPresenceTTL-maxHeartbeat {
		t.Fatalf("maxShardPullExpiry %s must be below remaining presence lease %s", maxShardPullExpiry, workerPresenceTTL-maxHeartbeat)
	}
	if workerLimitMarkerTTL <= workerPresenceTTL {
		t.Fatalf("workerLimitMarkerTTL %s must exceed workerPresenceTTL %s", workerLimitMarkerTTL, workerPresenceTTL)
	}
	if workerReconcileInterval <= workerPresenceTTL {
		t.Fatalf("workerReconcileInterval %s must exceed workerPresenceTTL %s", workerReconcileInterval, workerPresenceTTL)
	}
}

func TestShardHandoffNaksInFlightDeliveryForReleasedShard(t *testing.T) {
	testInFlightPull(t, false)
}

func TestWorkerShutdownNaksInFlightDelivery(t *testing.T) {
	testInFlightPull(t, true)
}

func testInFlightPull(t *testing.T, shutdown bool) {
	t.Helper()
	queue := harnessTestQueue(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sessionUUID := uuid.NewString()
	shard := SessionShard(sessionUUID)
	consumer := queue.turnsShards[shard]

	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	shardCtx, cancelShard := context.WithCancel(workerCtx)
	defer cancelShard()
	worker := New(nil, queue, slog.New(slog.DiscardHandler))

	var nextID atomic.Int64
	var deliveries sync.WaitGroup
	handled := make(chan jetstream.Msg, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.runConsumerPoller(workerCtx, shardCtx, consumer, 30*time.Second, 10*time.Second, &nextID, &deliveries, func(_ context.Context, _ int, msg jetstream.Msg) {
			handled <- msg
		})
	}()

	observer, err := queue.js.Consumer(ctx, TurnsStreamName, TurnsShardConsumerName(shard))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		info, err := observer.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if info.NumWaiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for shard pull request to register")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if shutdown {
		stopWorker()
	} else {
		cancelShard()
	}

	if _, err := queue.js.Publish(ctx, turnSubject(sessionUUID, sessionUUID), []byte("handoff-msg")); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out waiting for released shard poller to finish")
	}
	deliveries.Wait()

	select {
	case got := <-handled:
		t.Fatalf("released shard poller dispatched message instead of releasing: %q", string(got.Data()))
	default:
	}

	redelivered, err := fetchConsumer(ctx, consumer, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if redelivered == nil {
		t.Fatal("expected immediate delivery after released shard poller drained")
	}
	if string(redelivered.Data()) != "handoff-msg" {
		t.Fatalf("redelivered payload = %q, want handoff-msg", string(redelivered.Data()))
	}
	if err := redelivered.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
}

func expectedSessionOwner(sessionUUID string, members []string) string {
	shard := SessionShard(sessionUUID)
	for _, m := range members {
		if slices.Contains(ComputeOwnedShards(m, members), shard) {
			return m
		}
	}
	return ""
}

func waitForDisjointOwnership(t *testing.T, ctx context.Context, trackers []*StatusTracker, wantTotal int) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		seen := make(map[int]bool, wantTotal)
		disjoint := true
		for _, tr := range trackers {
			tr.mu.Lock()
			shards := slices.Clone(tr.ownedShards)
			tr.mu.Unlock()
			for _, s := range shards {
				if seen[s] {
					disjoint = false
				}
				seen[s] = true
			}
		}
		if disjoint && len(seen) == wantTotal {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("shard ownership did not converge to %d disjoint shards (got %d, disjoint=%t)", wantTotal, len(seen), disjoint)
		case <-ticker.C:
		}
	}
}

type shutdownKV struct {
	jetstream.KeyValue
	watcher *shutdownWatcher
	events  []string
}

func (k *shutdownKV) Put(context.Context, string, []byte) (uint64, error) { return 1, nil }
func (k *shutdownKV) WatchAll(context.Context, ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	k.watcher.kv = k
	return k.watcher, nil
}
func (k *shutdownKV) Delete(ctx context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if ctx.Err() == nil {
		k.events = append(k.events, "delete "+key)
	}
	return nil
}

type shutdownWatcher struct {
	jetstream.KeyWatcher
	kv   *shutdownKV
	stop context.CancelFunc
}

func (w *shutdownWatcher) Updates() <-chan jetstream.KeyValueEntry {
	w.stop()
	return nil
}
func (w *shutdownWatcher) Stop() error {
	w.kv.events = append(w.kv.events, "stop")
	return nil
}

func TestShutdownDeregistersBeforeWatcherStop(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	kv := &shutdownKV{watcher: &shutdownWatcher{stop: stop}}
	watchShardOwnership(ctx, kv, "w1", nil, func([]int) {})
	if !slices.Equal(kv.events, []string{"delete w1", "stop"}) {
		t.Fatal(kv.events)
	}
}

type fakeKVEntry struct {
	jetstream.KeyValueEntry
	key string
	op  jetstream.KeyValueOp
}

func (e fakeKVEntry) Key() string                     { return e.key }
func (e fakeKVEntry) Operation() jetstream.KeyValueOp { return e.op }

func TestUpdateMembershipIncrementalAndIdempotent(t *testing.T) {
	members := map[string]struct{}{"w1": {}}
	if updateMembership(members, "w1", fakeKVEntry{key: "w1", op: jetstream.KeyValuePut}) {
		t.Fatal("self Put should not trigger membership change")
	}
	if updateMembership(members, "w1", fakeKVEntry{key: "w1", op: jetstream.KeyValueDelete}) {
		t.Fatal("self Delete should not trigger membership change")
	}
	if !updateMembership(members, "w1", fakeKVEntry{key: "w2", op: jetstream.KeyValuePut}) {
		t.Fatal("new member Put should trigger membership change")
	}
	if updateMembership(members, "w1", fakeKVEntry{key: "w2", op: jetstream.KeyValuePut}) {
		t.Fatal("existing member heartbeat Put should not trigger membership change")
	}
	if !updateMembership(members, "w1", fakeKVEntry{key: "w2", op: jetstream.KeyValuePurge}) {
		t.Fatal("existing member Purge should trigger membership change")
	}
	if updateMembership(members, "w1", fakeKVEntry{key: "w2", op: jetstream.KeyValueDelete}) {
		t.Fatal("duplicate Delete for absent member should not trigger membership change")
	}
}

func TestReconcileMemberSetNoopAndChange(t *testing.T) {
	members := map[string]struct{}{"w1": {}, "w2": {}}
	if reconcileMemberSet(members, "w1", []string{"w1", "w2"}) {
		t.Fatal("identical member set should not report change")
	}
	if !reconcileMemberSet(members, "w1", []string{"w2", "w3"}) {
		t.Fatal("added member should report change")
	}
	if _, ok := members["w1"]; !ok {
		t.Fatal("selfKey must be retained after reconcile")
	}
	if _, ok := members["w3"]; !ok {
		t.Fatal("w3 should be present after reconcile")
	}
	if !reconcileMemberSet(members, "w1", nil) {
		t.Fatal("removed members should report change")
	}
	if len(members) != 1 {
		t.Fatalf("expected only selfKey remaining, got %v", members)
	}
}

func TestProvisionWorkersKVConfiguresLimitMarkerAndRebuildsLegacyBucket(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if _, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:   WorkersKVBucketName,
		TTL:      6 * time.Second,
		Storage:  jetstream.MemoryStorage,
		Replicas: 1,
		History:  1,
	}); err != nil {
		t.Fatal(err)
	}

	kv, err := provisionWorkersKV(ctx, js, 1)
	if err != nil {
		t.Fatal(err)
	}
	status, err := kv.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.TTL() != workerPresenceTTL {
		t.Fatalf("TTL = %s, want %s", status.TTL(), workerPresenceTTL)
	}
	if status.LimitMarkerTTL() != workerLimitMarkerTTL {
		t.Fatalf("LimitMarkerTTL = %s, want %s", status.LimitMarkerTTL(), workerLimitMarkerTTL)
	}
}

func TestWorkerCrashFailoverViaTTLLimitMarkerWithMetaOnlyWatch(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()

	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:         WorkersKVBucketName,
		TTL:            400 * time.Millisecond,
		LimitMarkerTTL: 2 * time.Second,
		Storage:        jetstream.MemoryStorage,
		Replicas:       1,
		History:        1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, "worker-2", []byte("1")); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var owned []int
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShardOwnershipWithOptions(watchCtx, kv, "worker-1", slog.New(slog.DiscardHandler), func(next []int) {
			mu.Lock()
			owned = slices.Clone(next)
			mu.Unlock()
		}, presenceOptions{
			heartbeatInterval: 100 * time.Millisecond,
			reconcileInterval: 30 * time.Second,
			jitter:            0.1,
			kvOpTimeout:       time.Second,
		})
	}()
	defer func() {
		stopWatch()
		<-done
	}()

	twoNodeShards := ComputeOwnedShards("worker-1", []string{"worker-1", "worker-2"})
	waitForOwnedShards(t, ctx, &mu, &owned, twoNodeShards, "two-node convergence")
	waitForOwnedShards(t, ctx, &mu, &owned, allAffinityShards(), "TTL limit marker takeover")
}

func waitForOwnedShards(t *testing.T, ctx context.Context, mu *sync.Mutex, current *[]int, want []int, label string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		mu.Lock()
		got := slices.Clone(*current)
		mu.Unlock()
		if slices.Equal(got, want) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s: got len=%d, want len=%d", label, len(got), len(want))
		case <-ticker.C:
		}
	}
}

type controlledPresenceKV struct {
	jetstream.KeyValue
	mu             sync.Mutex
	failPut        bool
	putCount       int
	deleted        bool
	putAfterDelete bool
	keys           []string
	updates        chan jetstream.KeyValueEntry
}

func (k *controlledPresenceKV) Put(context.Context, string, []byte) (uint64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.deleted {
		k.putAfterDelete = true
	}
	k.putCount++
	if k.failPut {
		return 0, context.DeadlineExceeded
	}
	return uint64(k.putCount), nil
}

func (k *controlledPresenceKV) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	k.mu.Lock()
	k.deleted = true
	k.mu.Unlock()
	return nil
}

func (k *controlledPresenceKV) Keys(context.Context, ...jetstream.WatchOpt) ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.keys), nil
}

func (k *controlledPresenceKV) WatchAll(context.Context, ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	return &controlledWatcher{updates: k.updates}, nil
}

type controlledWatcher struct {
	jetstream.KeyWatcher
	updates chan jetstream.KeyValueEntry
}

func (w *controlledWatcher) Updates() <-chan jetstream.KeyValueEntry { return w.updates }
func (w *controlledWatcher) Stop() error                             { return nil }

func TestIndependentHeartbeatContinuesWhileOnChangeBlocksAndStopsBeforeDelete(t *testing.T) {
	kv := &controlledPresenceKV{
		keys:    []string{"w1", "w2"},
		updates: make(chan jetstream.KeyValueEntry, 8),
	}
	kv.updates <- fakeKVEntry{key: "w2", op: jetstream.KeyValuePut}
	kv.updates <- nil

	blockChange := make(chan struct{})
	enteredChange := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShardOwnershipWithOptions(ctx, kv, "w1", nil, func([]int) {
			select {
			case enteredChange <- struct{}{}:
			default:
			}
			<-blockChange
		}, presenceOptions{
			heartbeatInterval: 30 * time.Millisecond,
			reconcileInterval: time.Minute,
			jitter:            0.1,
			kvOpTimeout:       time.Second,
		})
	}()

	<-enteredChange
	deadline := time.After(time.Second)
	for {
		kv.mu.Lock()
		puts := kv.putCount
		kv.mu.Unlock()
		if puts >= 4 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("expected heartbeat puts to continue while onChange blocked, got %d", puts)
		case <-time.After(15 * time.Millisecond):
		}
	}

	close(blockChange)
	cancel()
	<-done

	kv.mu.Lock()
	putAfterDelete := kv.putAfterDelete
	deleted := kv.deleted
	kv.mu.Unlock()
	if !deleted {
		t.Fatal("expected worker presence Delete on shutdown")
	}
	if putAfterDelete {
		t.Fatal("heartbeat Put occurred after Delete")
	}
}

func TestDegradedHeartbeatPreventsWatchOverrideAndRecoversOnPutSuccess(t *testing.T) {
	kv := &controlledPresenceKV{
		keys:    []string{"w1", "w2"},
		updates: make(chan jetstream.KeyValueEntry, 8),
	}
	kv.updates <- fakeKVEntry{key: "w2", op: jetstream.KeyValuePut}
	kv.updates <- nil

	var mu sync.Mutex
	var owned []int
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShardOwnershipWithOptions(watchCtx, kv, "w1", nil, func(next []int) {
			mu.Lock()
			owned = slices.Clone(next)
			mu.Unlock()
		}, presenceOptions{
			heartbeatInterval: 40 * time.Millisecond,
			reconcileInterval: time.Minute,
			jitter:            0,
			kvOpTimeout:       time.Second,
		})
	}()
	defer func() {
		stopWatch()
		<-done
	}()

	twoNodeShards := ComputeOwnedShards("w1", []string{"w1", "w2"})
	waitForOwnedShards(t, ctx, &mu, &owned, twoNodeShards, "initial two-node ownership")

	kv.mu.Lock()
	kv.failPut = true
	kv.mu.Unlock()
	waitForOwnedShards(t, ctx, &mu, &owned, allAffinityShards(), "degraded all-shards fallback")

	kv.updates <- fakeKVEntry{key: "w3", op: jetstream.KeyValuePut}
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	stillAll := slices.Equal(owned, allAffinityShards())
	mu.Unlock()
	if !stillAll {
		t.Fatal("watch update overrode degraded all-shards fallback")
	}

	kv.mu.Lock()
	kv.keys = []string{"w1", "w2", "w3"}
	kv.failPut = false
	kv.mu.Unlock()
	threeNodeShards := ComputeOwnedShards("w1", []string{"w1", "w2", "w3"})
	waitForOwnedShards(t, ctx, &mu, &owned, threeNodeShards, "recovered three-node ownership")
}

func TestProvisionWorkersKVPreservesBucketOnNonConfigErrors(t *testing.T) {
	if isKVConfigConflictError(context.DeadlineExceeded) {
		t.Fatal("timeout error must not be treated as KV config conflict")
	}
	if isKVConfigConflictError(&jetstream.APIError{Code: 503, ErrorCode: 10008, Description: "no responders"}) {
		t.Fatal("503 APIError must not be treated as KV config conflict")
	}
	if !isKVConfigConflictError(&jetstream.APIError{Code: 400, ErrorCode: 10052, Description: "stream config mismatch"}) {
		t.Fatal("400 APIError should be treated as KV config conflict")
	}
	if !isKVConfigConflictError(jetstream.ErrStreamNameAlreadyInUse) {
		t.Fatal("ErrStreamNameAlreadyInUse should be treated as KV config conflict")
	}

	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	kv, err := provisionWorkersKV(ctx, js, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, "worker-alive", []byte("1")); err != nil {
		t.Fatal(err)
	}

	expiredCtx, cancelExpired := context.WithCancel(ctx)
	cancelExpired()
	if _, err := provisionWorkersKV(expiredCtx, js, 1); err == nil {
		t.Fatal("expected error with canceled context")
	}

	entry, err := kv.Get(ctx, "worker-alive")
	if err != nil || string(entry.Value()) != "1" {
		t.Fatalf("existing bucket entry was lost after failed provision: entry=%v err=%v", entry, err)
	}
}

func TestWatchInitialSyncTimeoutTriggersEarlyReconcile(t *testing.T) {
	kv := &controlledPresenceKV{
		keys:    []string{"w1", "w2"},
		updates: make(chan jetstream.KeyValueEntry, 4),
	}

	var mu sync.Mutex
	var owned []int
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShardOwnershipWithOptions(watchCtx, kv, "w1", nil, func(next []int) {
			mu.Lock()
			owned = slices.Clone(next)
			mu.Unlock()
		}, presenceOptions{
			heartbeatInterval:  500 * time.Millisecond,
			initialSyncTimeout: 60 * time.Millisecond,
			reconcileInterval:  time.Minute,
			jitter:             0,
			kvOpTimeout:        time.Second,
		})
	}()
	defer func() {
		stopWatch()
		<-done
	}()

	twoNodeShards := ComputeOwnedShards("w1", []string{"w1", "w2"})
	waitForOwnedShards(t, ctx, &mu, &owned, twoNodeShards, "early initial sync reconcile")
}

func TestNextHeartbeatWaitSubtractsElapsed(t *testing.T) {
	if got := nextHeartbeatWait(3*time.Second, 800*time.Millisecond); got != 2200*time.Millisecond {
		t.Fatalf("nextHeartbeatWait = %s, want 2.2s", got)
	}
	if got := nextHeartbeatWait(3*time.Second, 4*time.Second); got != workerMinHeartbeatWait {
		t.Fatalf("nextHeartbeatWait = %s, want %s", got, workerMinHeartbeatWait)
	}
	if got := nextHeartbeatWait(50*time.Millisecond, 100*time.Millisecond); got != 50*time.Millisecond {
		t.Fatalf("nextHeartbeatWait = %s, want 50ms", got)
	}
}
