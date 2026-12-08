package harnessworker

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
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

		worker := New(nil, wQueue, "", slog.New(slog.DiscardHandler)).WithWorkerID(wid)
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
