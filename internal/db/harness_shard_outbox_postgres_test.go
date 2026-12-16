//go:build integration

package db_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type shardOutboxState struct {
	Joined    bool   `json:"joined"`
	Synced    bool   `json:"synced"`
	Publisher string `json:"publisher"`
	Marked    bool   `json:"marked"`
	Snapshot  bool   `json:"snapshot"`
	Holder    int    `json:"holder"`
	Epoch     int64  `json:"epoch"`
	Stale     bool   `json:"stale"`
	Busy      bool   `json:"busy"`
	Retry     int    `json:"retry"`
	Hydrated  int    `json:"hydrated"`
	Calls     int64  `json:"calls"`
	Replies   int    `json:"replies"`
	Messages  uint64 `json:"messages"`
	Replayed  bool   `json:"replayed"`
}

type shardOutboxReplay struct {
	mainReplay
	newConsumer                              jetstream.Consumer
	broker                                   traceBroker
	publisher                                *publisher
	oldKey, newKey                           string
	joined, synced, snapshot, busy, replayed bool
}

func TestHarnessTraceShardOutbox(t *testing.T) {
	db.RunHarnessTraces(t, "shardOutbox", func(t *testing.T, source, data []byte) error {
		r := shardOutboxReplay{mainReplay: mainReplay{t: t}}
		return harnesstrace.Replay("shardOutbox", source, data, r.apply, r.observe)
	})
}

func (r *shardOutboxReplay) owns(key string, both bool) bool {
	members := []string{key}
	if both {
		members = []string{r.oldKey, r.newKey}
	}
	return slices.Contains(harnessworker.ComputeOwnedShards(key, members), harnessworker.SessionShard(r.ref.SessionUUID))
}

func (r *shardOutboxReplay) init() error {
	b, err := r.initBroker()
	if err != nil {
		return err
	}
	r.broker = b
	r.oldKey, r.newKey = "worker-a", "worker-b"
	if r.owns(r.oldKey, true) {
		r.oldKey, r.newKey = r.newKey, r.oldKey
	}
	turn, ok, err := r.store.FindDispatchableHarnessTurn(r.t.Context(), r.ref)
	if err != nil || !ok {
		return fmt.Errorf("initial dispatch=%t: %v", ok, err)
	}
	p, err := startPublisher(r.t, b.url, db.HarnessWake{Turn: turn.Ref, InputUUID: turn.Ref.UUID}, true)
	if err != nil {
		return err
	}
	r.publisher = p
	for _, step := range [][2]string{{"accept", "accepted"}, {"pubAck", "confirmed"}} {
		if err = p.in.Encode(step[0]); err != nil {
			return err
		}
		if err = p.expect(step[1]); err != nil {
			return err
		}
	}
	return nil
}

func (r *shardOutboxReplay) closePublisher(crash bool) error {
	ctx := r.t.Context()
	if !crash {
		if err := r.store.MarkHarnessTurnPublished(ctx, r.ref); err != nil {
			return err
		}
	}
	if err := r.publisher.stop(crash); err != nil {
		return err
	}
	r.publisher = nil
	_, found, err := r.store.FindDispatchableHarnessTurn(ctx, r.ref)
	r.snapshot = found
	return err
}

func (r *shardOutboxReplay) join() error {
	nc, err := nats.Connect(r.broker.url)
	if err != nil {
		return err
	}
	r.t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	r.newConsumer, err = js.Consumer(r.t.Context(), harnessworker.TurnsStreamName, harnessworker.TurnsConsumerNameForSession(r.ref.SessionUUID))
	r.joined = err == nil
	return err
}

func (r *shardOutboxReplay) pull(op string, w int) error {
	if w == 2 {
		old := r.consumer
		r.consumer = r.newConsumer
		defer func() { r.consumer = old }()
	}
	r.msg = nil
	return r.deliver(op, w)
}

func (r *shardOutboxReplay) claim(w int) error {
	if w == 1 && !r.owns(r.oldKey, r.synced) || w == 2 && (!r.joined || !r.owns(r.newKey, true)) {
		return errors.New("claim outside worker shard view")
	}
	if err := r.pull("claim", w); err != nil {
		return err
	}
	return r.runAttempt("response", w)
}

func (r *shardOutboxReplay) republish(replay bool) error {
	if !r.snapshot {
		return errors.New("missing publisher snapshot")
	}
	if replay {
		if err := expireTraceIDs(r.t, r.broker.js, r.stream, r.msg.Subject()); err != nil {
			return err
		}
		r.replayed = true
		r.deliveries = 0
		r.msg = nil
		r.state.Msg = "ready"
	}
	if err := r.sendInput(r.broker); err != nil {
		return err
	}
	r.snapshot = false
	return r.store.MarkHarnessTurnPublished(r.t.Context(), r.ref)
}

func (r *shardOutboxReplay) apply(c harnesstrace.Command) error {
	switch c.Op {
	case "init":
		return r.init()
	case "joinWorker":
		return r.join()
	case "refresh":
		r.synced = true
	case "mark", "crashPublisher":
		return r.closePublisher(c.Op == "crashPublisher")
	case "republish", "replay":
		return r.republish(c.Op == "replay")
	case "claimOld":
		return r.claim(1)
	case "claimNew":
		return r.claim(2)
	case "conflict":
		old := r.msg
		err := r.pull("busy", 2)
		r.msg = old
		r.busy = true
		return err
	case "expire":
		return r.mainReplay.apply(c)
	case "late":
		return r.runAttempt("lostLease", 1)
	case "deferRetry":
		a := r.attempts[1]
		if err := r.finish("deferRetry", a); err != nil {
			return err
		}
		delete(r.attempts, 1)
		if err := a.process.stop(false); err != nil {
			return err
		}
		return r.nak()
	case "commit":
		w := 1
		if r.attempts[2] != nil {
			w = 2
		}
		return r.runAttempt("commit", w)
	case "ack":
		if r.msg == nil {
			if r.joined {
				return r.pull("ack", 2)
			}
			return r.pull("ack", 1)
		}
		return r.ack()
	default:
		return errors.New("unknown shard operation")
	}
	return nil
}

func (r *shardOutboxReplay) observe() (shardOutboxState, error) {
	var s shardOutboxState
	main, err := r.mainReplay.observe()
	if err != nil {
		return s, err
	}
	ctx := r.t.Context()
	turn, found, err := r.store.FindHarnessTurn(ctx, r.ref)
	if err != nil {
		return s, err
	}
	info, err := r.stream.Info(ctx)
	if err != nil {
		return s, err
	}
	s = shardOutboxState{
		Joined: r.joined && r.owns(r.newKey, true), Synced: !r.owns(r.oldKey, r.synced),
		Publisher: "closed", Marked: found && turn.PublishedAt != nil, Snapshot: r.snapshot,
		Busy: r.busy, Epoch: main.Epoch, Retry: main.Retry, Hydrated: main.Hydrated,
		Calls: main.Calls, Replies: main.Replies, Messages: info.State.Msgs, Replayed: r.replayed,
	}
	if r.publisher != nil {
		s.Publisher = "confirmed"
	}
	for worker, attempt := range r.attempts {
		if main.Live && attempt.claim.Lease.Epoch == main.Epoch {
			s.Holder = worker
		} else {
			s.Stale = true
		}
	}
	return s, nil
}

func TestHarnessShardOutboxConcurrentPostgres(t *testing.T) {
	r := shardOutboxReplay{mainReplay: mainReplay{t: t}}
	run := func(op string) {
		t.Helper()
		if err := r.apply(harnesstrace.Command{Op: op}); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		if _, err := r.observe(); err != nil {
			t.Fatalf("after %s: %v", op, err)
		}
	}
	for _, op := range []string{"init", "crashPublisher", "claimOld", "joinWorker", "conflict", "refresh", "expire", "claimNew"} {
		run(op)
	}
	old, current := r.attempts[1], r.attempts[2]
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() { <-start; result <- r.finish("commit", old) }()
	close(start)
	commitErr := r.finish("commit", current)
	if lateErr := <-result; !errors.Is(lateErr, db.ErrWorkerEpochMismatch) || commitErr != nil {
		t.Fatalf("old=%v new=%v", lateErr, commitErr)
	}
	for w, a := range r.attempts {
		if err := a.process.stop(false); err != nil {
			t.Fatal(err)
		}
		delete(r.attempts, w)
	}
	run("ack")
	run("replay")
	run("ack")
	s, err := r.observe()
	if err != nil || s.Epoch != 2 || s.Replies != 1 || s.Calls != 2 || s.Messages != 0 || s.Marked || s.Holder != 0 {
		t.Fatalf("after replay %+v: %v", s, err)
	}
}
