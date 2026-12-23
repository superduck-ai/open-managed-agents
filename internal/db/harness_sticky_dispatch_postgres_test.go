//go:build integration

package db_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type stickyState struct {
	Direct   int   `json:"direct"`
	Eligible bool  `json:"eligible"`
	Epoch    int64 `json:"epoch"`
	Expired  bool  `json:"expired"`
	Fallback bool  `json:"fallback"`
	Input    int   `json:"input"`
	Invalid  bool  `json:"invalid"`
	Local    bool  `json:"local"`
	Owner    int   `json:"owner"`
	Queued   []int `json:"queued"`
	Receipts []int `json:"receipts"`
	Replies  int   `json:"replies"`
	Routed   bool  `json:"routed"`
	Stale    int64 `json:"stale"`
	Wake     bool  `json:"wake"`
}

type stickyReplay struct {
	mainReplay
	broker       traceBroker
	child        *traceProcess
	wakes        []db.HarnessWake
	base         int64
	current, old *mainAttempt
	stateView    stickyState
}

type stickyEnvelope struct {
	Turn db.HarnessTurnRef `json:"turn"`
	Kind string            `json:"kind"`
}

type stickyRequest struct {
	URL   string `json:"url"`
	Reply bool   `json:"reply"`
}

func TestStickyReceiverProcess(t *testing.T) {
	if os.Getenv("OMA_TRACE_CHILD") != "sticky" {
		return
	}
	input := json.NewDecoder(os.Stdin)
	var req stickyRequest
	if err := input.Decode(&req); err != nil {
		t.Fatal(err)
	}
	nc, err := nats.Connect(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	sub, err := nc.SubscribeSync("oma.harness.dispatch.v1.trace.inc.resume")
	if err != nil {
		t.Fatal(err)
	}
	if err = nc.Flush(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "ready")
	msg, err := sub.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var env stickyEnvelope
	if err = json.Unmarshal(msg.Data, &env); err != nil || env.Kind != db.HarnessTurnRecovery {
		t.Fatal("unexpected direct input")
	}
	if req.Reply {
		if err = msg.Respond([]byte(`{"status":"accepted"}`)); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Fprintln(os.Stdout, env.Turn.UUID)
	var end string
	if err = input.Decode(&end); err != nil || end != "finish" {
		t.Fatal("unexpected exit")
	}
}

func TestHarnessTraceStickyDispatch(t *testing.T) {
	db.RunHarnessTraces(t, "stickyDispatch", func(t *testing.T, source, data []byte) error {
		r := stickyReplay{mainReplay: mainReplay{t: t}}
		return harnesstrace.Replay("stickyDispatch", source, data, r.apply, r.observe)
	})
}

func (r *stickyReplay) init() error {
	ctx := r.t.Context()
	b, err := r.initBroker()
	if err != nil {
		return err
	}
	r.broker = b
	r.stream, err = b.js.Stream(ctx, harnessworker.ResumesStreamName)
	if err != nil {
		return err
	}
	r.consumer, err = r.stream.Consumer(ctx, harnessworker.ResumesConsumerName)
	if err != nil {
		return err
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(r.t).Addr()})
	r.t.Cleanup(func() { _ = client.Close() })
	store := harnessworker.NewRedisAffinityStore(client)
	b.queue.WithAffinityStore(store)
	if err = store.Set(ctx, r.ref.SessionUUID, harnessworker.AffinityEntry{WorkerID: "trace", Incarnation: "inc"}); err != nil {
		return err
	}
	seed, err := r.store.ClaimHarnessTurn(ctx, r.ref, db.HarnessTurnDelivery{InputUUID: r.ref.UUID}, "seed", time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	r.base = seed.Lease.Epoch
	if err = r.mainReplay.apply(harnesstrace.Command{Op: "expire"}); err != nil {
		return err
	}
	if err = r.recoverWake(); err != nil {
		return err
	}
	r.stateView.Receipts = []int{}
	_, err = r.database.ExecContext(ctx, `UPDATE harness_thread_wakes SET fallback_at=now()+interval '1 hour' WHERE turn_uuid=$1`, r.ref.UUID)
	return err
}

func (r *stickyReplay) recoverWake() error {
	ctx := r.t.Context()
	n, err := r.store.RecoverExpiredHarnessTurns(ctx, 64)
	if err != nil || n != 1 {
		return fmt.Errorf("recovered %d: %v", n, err)
	}
	wakes, err := r.store.ListReadyHarnessInputs(ctx, 64)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != db.HarnessTurnRecovery || wakes[0].Turn.UUID != r.ref.UUID {
		return fmt.Errorf("expected one recovery wake: %v", err)
	}
	if len(r.wakes) > 0 && wakes[0].InputUUID == r.wakes[0].InputUUID {
		return errors.New("reused wake")
	}
	r.wakes = append(r.wakes, wakes[0])
	return nil
}

func (r *stickyReplay) send(op string) error {
	direct := op != "publish"
	reply := op == "accepted"
	ctx := r.t.Context()
	wake := r.wakes[len(r.wakes)-1]
	if direct {
		child, err := startTraceProcess(r.t, "TestStickyReceiverProcess", "sticky")
		if err != nil {
			return err
		}
		r.child = child
		if err = child.in.Encode(stickyRequest{URL: r.broker.url, Reply: reply}); err != nil {
			return err
		}
		if err = child.expect("ready"); err != nil {
			return err
		}
	} else {
		ready, err := r.store.ListReadyHarnessInputs(ctx, 64)
		if err != nil || len(ready) != 1 || ready[0].InputUUID != wake.InputUUID {
			return fmt.Errorf("missing fallback wake: %v", err)
		}
	}
	sender := r.broker.queue.InputSender(db.Session{UUID: r.ref.SessionUUID, OrganizationUUID: r.ref.OrganizationUUID, WorkspaceUUID: r.ref.WorkspaceUUID}).(interface {
		SendToInputQueueWithRoute(context.Context, cloudharness.InputMessage, string, bool) (bool, error)
	})
	accepted, err := sender.SendToInputQueueWithRoute(ctx, cloudharness.InputMessage{GroupID: cloudharness.ThreadID(wake.Turn.ThreadUUID), Content: cloudharness.TurnRecovery{}}, wake.InputUUID, direct)
	if err != nil || accepted != reply {
		return fmt.Errorf("accepted=%t: %v", accepted, err)
	}
	if direct {
		if err = r.child.expect(wake.InputUUID); err != nil {
			return err
		}
		r.stateView.Direct = len(r.wakes)
		r.stateView.Routed = true
	}
	if !accepted {
		r.stateView.Receipts = []int{len(r.wakes)}
	}
	return nil
}

func (r *stickyReplay) resolve(wake db.HarnessWake) (db.HarnessTask, bool, error) {
	ref := wake.Turn
	ref.UUID = wake.InputUUID
	return r.store.HarnessResumeWork(r.t.Context(), ref, wake.Kind)
}

func (r *stickyReplay) takeGlobal() (jetstream.Msg, error) {
	for _, wake := range r.wakes {
		msg, err := r.consumer.Next(jetstream.FetchMaxWait(2 * time.Second))
		if err != nil {
			return nil, err
		}
		if msg.Headers().Get("Nats-Msg-Id") != wake.Kind+":"+wake.InputUUID {
			return nil, errors.New("wrong global input")
		}
		if wake.InputUUID == r.wakes[len(r.wakes)-1].InputUUID {
			return msg, nil
		}
		if _, found, err := r.resolve(wake); err != nil || found {
			return nil, fmt.Errorf("obsolete input resolved: %v", err)
		}
	}
	return nil, errors.New("missing global input")
}

func (r *stickyReplay) claim(worker string) error {
	ctx := r.t.Context()
	var msg jetstream.Msg
	var err error
	if worker == "2" {
		msg, err = r.takeGlobal()
		if err != nil {
			return err
		}
		r.stateView.Owner = 2
	} else {
		if err = r.child.stop(false); err != nil {
			return err
		}
		r.stateView.Direct = 0
		r.stateView.Owner = 1
	}
	wake := r.wakes[len(r.wakes)-1]
	task, found, err := r.resolve(wake)
	if err != nil || !found || task.InputUUID != wake.InputUUID {
		return fmt.Errorf("missing resume work: %v", err)
	}
	delivery := db.HarnessTurnDelivery{InputUUID: task.InputUUID, Kind: task.Kind, TaskUUID: task.UUID, ToolUUID: task.ToolUUID}
	claim, err := r.store.ClaimHarnessTurn(ctx, task.Ref, delivery, worker, time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	r.current = &mainAttempt{claim: claim, received: true}
	if _, err = r.store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, db.HarnessModelStart, nil, nil); err != nil {
		return err
	}
	if msg != nil {
		r.msg = msg
		return nil
	}
	_, err = r.store.ClaimHarnessTurn(ctx, task.Ref, delivery, "duplicate", time.Now().Add(time.Minute))
	var conflict *db.HarnessClaimConflict
	if !errors.As(err, &conflict) {
		return fmt.Errorf("global duplicate should conflict: %v", err)
	}
	return nil
}

func (r *stickyReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	s := &r.stateView
	switch c.Op {
	case "init":
		return r.init()
	case "accepted", "lostReply", "publish":
		return r.send(c.Op)
	case "dropDirect":
		s.Direct = 0
		return r.child.stop(true)
	case "due":
		s.Fallback = true
		_, err := r.database.ExecContext(ctx, `UPDATE harness_thread_wakes SET fallback_at=now() WHERE turn_uuid=$1`, r.ref.UUID)
		return err
	case "markWith":
		gen := 1
		if c.Args[0] == "2" {
			gen = 2
		}
		if gen > len(r.wakes) || len(s.Receipts) != 1 || s.Receipts[0] != gen {
			return errors.New("missing receipt")
		}
		s.Receipts = []int{}
		return r.store.MarkHarnessInputPublished(ctx, r.wakes[gen-1])
	case "claim":
		return r.claim(c.Args[0])
	case "expire":
		return r.mainReplay.apply(c)
	case "sweep":
		s.Fallback = true
		s.Owner = 0
		r.old, r.current = r.current, nil
		return r.recoverWake()
	case "lateWith":
		if err := r.finish("commit", r.old); !errors.Is(err, db.ErrWorkerEpochMismatch) {
			return fmt.Errorf("stale commit: %v", err)
		}
		r.old = nil
	case "commit":
		s.Owner = 0
		if err := r.finish("commit", r.current); err != nil {
			return err
		}
		if r.msg != nil {
			return r.msg.DoubleAck(ctx)
		}
	default:
		return errors.New("unknown sticky operation")
	}
	return nil
}

func (r *stickyReplay) observe() (stickyState, error) {
	s := r.stateView
	ctx := r.t.Context()
	var running bool
	var input string
	err := r.database.QueryRowContext(ctx, `SELECT hts.worker_epoch,hts.execution_state='running',
 coalesce(l.expires_at<=now(),false), w.session_uuid IS NOT NULL,
 coalesce(hts.resume_input_uuid,''), w.next_dispatch_at IS NULL OR w.next_dispatch_at<=now(),
 (SELECT count(*) FROM session_events WHERE session_uuid=$2 AND event_type='agent.message')
 FROM harness_thread_state hts
 LEFT JOIN harness_thread_leases l ON l.session_uuid=hts.session_uuid AND l.thread_uuid=hts.thread_uuid
 LEFT JOIN harness_thread_wakes w ON w.session_uuid=hts.session_uuid AND w.thread_uuid=hts.thread_uuid
 WHERE hts.execution_input_uuid=$1`, r.ref.UUID, r.ref.SessionUUID).Scan(&s.Epoch, &running, &s.Expired, &s.Wake, &input, &s.Eligible, &s.Replies)
	if err != nil {
		return s, err
	}
	s.Epoch -= r.base
	s.Input = len(r.wakes)
	s.Invalid = running != (s.Owner != 0) || (s.Wake && input != r.wakes[s.Input-1].InputUUID)
	if r.old != nil {
		s.Stale = r.old.claim.Lease.Epoch - r.base
	}
	if s.Wake {
		ready, err := r.store.ListReadyHarnessInputs(ctx, 64)
		if err != nil || len(ready) > 1 || (len(ready) == 1) != s.Fallback {
			return s, fmt.Errorf("unexpected maintenance eligibility: %v", err)
		}
	}
	info, err := r.stream.Info(ctx)
	if err != nil {
		return s, err
	}
	s.Queued = []int{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq && seq > 0; seq++ {
		msg, err := r.stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return s, err
		}
		var env stickyEnvelope
		if err = json.Unmarshal(msg.Data, &env); err != nil {
			return s, err
		}
		if r.msg != nil && s.Owner == 2 && env.Turn.UUID == r.wakes[s.Input-1].InputUUID {
			continue
		}
		for i, wake := range r.wakes {
			if env.Turn.UUID == wake.InputUUID && env.Kind == wake.Kind {
				s.Queued = append(s.Queued, i+1)
			}
		}
	}
	held := 0
	if r.msg != nil && s.Owner == 2 {
		held = 1
	}
	if uint64(len(s.Queued)+held) != info.State.Msgs {
		return s, errors.New("unrecognized global message")
	}
	return s, nil
}

type queueCrashRequest struct {
	URL         string            `json:"url"`
	DatabaseURL string            `json:"database_url"`
	Schema      string            `json:"schema"`
	Ack         bool              `json:"ack"`
	Ref         db.HarnessTurnRef `json:"ref"`
}

func TestQueueHandoffProcess(t *testing.T) {
	if os.Getenv("OMA_TRACE_CHILD") != "queue-handoff" {
		return
	}
	in := json.NewDecoder(os.Stdin)
	var req queueCrashRequest
	if err := in.Decode(&req); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_MIGRATION_DATABASE_URL", req.DatabaseURL)
	store := db.NewTraceWorkerStore(t, req.Schema)
	nc, err := nats.Connect(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	c, err := js.Consumer(ctx, harnessworker.TurnsStreamName, harnessworker.TurnsConsumerName)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := c.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil || msg.Headers().Get("Nats-Msg-Id") != req.Ref.UUID {
		t.Fatalf("unexpected input: %v", err)
	}
	d := db.HarnessTurnDelivery{FromTurnsQueue: true, InputUUID: req.Ref.UUID}
	claim, err := store.ClaimHarnessTurn(ctx, req.Ref, d, "fallback", time.Now().Add(time.Minute))
	if err != nil || !claim.RecoveryScheduled || claim.Lease.Epoch != 0 {
		t.Fatalf("handoff failed: %v", err)
	}
	if req.Ack {
		if err = msg.DoubleAck(ctx); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Fprintln(os.Stdout, "scheduled")
	var exit bool
	if err = in.Decode(&exit); err != nil {
		t.Fatal(err)
	}
}

func TestHarnessQueueCrashPostgres(t *testing.T) {
	for _, ack := range []bool{false, true} {
		t.Run(fmt.Sprintf("acked=%t", ack), func(t *testing.T) {
			r := mainReplay{t: t}
			b, err := r.initBroker()
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if err = r.sendInput(b); err != nil {
				t.Fatal(err)
			}
			if err = r.store.MarkHarnessTurnPublished(ctx, r.ref); err != nil {
				t.Fatal(err)
			}
			d := db.HarnessTurnDelivery{InputUUID: r.ref.UUID}
			first, err := r.store.ClaimHarnessTurn(ctx, r.ref, d, "direct", time.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if err = r.apply(harnesstrace.Command{Op: "expire"}); err != nil {
				t.Fatal(err)
			}
			req := queueCrashRequest{URL: b.url, DatabaseURL: os.Getenv("TEST_MIGRATION_DATABASE_URL"), Ack: ack, Ref: r.ref}
			if err = r.database.QueryRowContext(ctx, "SELECT current_schema()").Scan(&req.Schema); err != nil {
				t.Fatal(err)
			}
			child, err := startTraceProcess(t, "TestQueueHandoffProcess", "queue-handoff")
			if err != nil {
				t.Fatal(err)
			}
			if err = child.in.Encode(req); err != nil {
				t.Fatal(err)
			}
			if err = child.expect("scheduled"); err != nil {
				t.Fatal(err)
			}
			if err = child.stop(true); err != nil {
				t.Fatal(err)
			}
			ready, err := r.store.ListReadyHarnessInputs(ctx, 64)
			if err != nil || len(ready) != 1 {
				t.Fatalf("ready after crash=%d err=%v", len(ready), err)
			}
			if !ack {
				if err = r.fetch(); err != nil || r.deliveries != 2 {
					t.Fatalf("deliveries=%d err=%v", r.deliveries, err)
				}
				d.FromTurnsQueue = true
				if _, err = r.store.ClaimHarnessTurn(ctx, r.ref, d, "stale", time.Now().Add(time.Minute)); !errors.Is(err, db.ErrInvalidState) {
					t.Fatalf("stale input: %v", err)
				}
				if err = r.ack(); err != nil {
					t.Fatal(err)
				}
			}
			if info, err := r.stream.Info(ctx); err != nil || info.State.Msgs != 0 {
				t.Fatalf("original input not drained: %v", err)
			}
			if wake := db.VerifyQueueHandoff(t, r.store, first); wake.InputUUID != ready[0].InputUUID {
				t.Fatal("recovery identity changed")
			}
		})
	}
}
