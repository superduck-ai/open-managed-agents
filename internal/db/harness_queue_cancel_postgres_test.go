//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type queueCancelState struct {
	Idle       int    `json:"idle"`
	First      string `json:"first"`
	Second     string `json:"second"`
	Dispatch   int    `json:"dispatch"`
	Ticket     bool   `json:"ticket"`
	Replay     bool   `json:"replay"`
	Snapshot   bool   `json:"snapshot"`
	Interrupts int    `json:"interrupts"`
	Replies    int    `json:"replies"`
	Status     string `json:"status"`
}

type queueCancelReplay struct {
	t        *testing.T
	database *sql.DB
	store    *DB
	refs     [2]HarnessTurnRef
	claims   [2]HarnessTurnClaim
	snapshot *HarnessTurn
	replay   bool
}

func TestHarnessTraceQueueCancel(t *testing.T) {
	RunHarnessTraces(t, "queueCancel", func(t *testing.T, source, data []byte) error {
		r := queueCancelReplay{t: t}
		return harnesstrace.Replay("queueCancel", source, data, r.apply, r.observe)
	})
}

func (r *queueCancelReplay) init() {
	_, r.database, r.store, r.refs[0] = newHarnessControlInput(r.t)
	r.refs[1] = appendHarnessTestInput(r.t, r.store, r.refs[0].SessionUUID, harnessControlSessionID, "sevt_queue_next")
}

func (r *queueCancelReplay) interrupt(target string) error {
	changes, err := r.store.AppendSessionUserEvents(r.t.Context(), r.refs[0].WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
	if err != nil {
		return err
	}
	if target != "" && (len(changes.HarnessControlSignals) != 1 || changes.HarnessControlSignals[0].RootTurnUUID != target) {
		return errors.New("missing or misdirected interrupt")
	}
	for _, signal := range changes.HarnessControlSignals {
		if signal.Action != HarnessControlActionCancel || signal.RootTurnUUID == "" {
			return fmt.Errorf("unexpected cancellation scope %q", signal.RootTurnUUID)
		}
	}
	return nil
}

func (r *queueCancelReplay) claim(index int) error {
	ref := r.refs[index]
	ctx := r.t.Context()
	claim, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID}, "trace", time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	r.claims[index] = claim
	_, err = r.store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil)
	return err
}

func (r *queueCancelReplay) finish(index int) error {
	c := r.claims[index]
	now := time.Now().UTC()
	reply := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_reply_" + r.refs[index].UUID, EventType: "agent.message", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`)}
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), c.Lease, c.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Text: "done"}})
	return err
}

func (r *queueCancelReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		r.init()
	case "scan":
		turn, found, err := r.store.FindDispatchableHarnessTurn(ctx, r.refs[0])
		if err != nil || !found {
			return fmt.Errorf("first dispatch found=%t: %v", found, err)
		}
		r.snapshot = &turn
	case "publish":
		if r.snapshot == nil {
			return errors.New("missing publisher snapshot")
		}
		ref := r.snapshot.Ref
		r.snapshot = nil
		r.replay = true
		return r.store.MarkHarnessTurnPublished(ctx, ref)
	case "claim":
		return r.claim(0)
	case "interrupt":
		target := ""
		for _, claim := range r.claims {
			if claim.Lease.Epoch != 0 {
				target = claim.Lease.Ref.UUID
			}
		}
		return r.interrupt(target)
	case "commit":
		_, live, err := r.store.FindHarnessTurn(ctx, r.refs[0])
		if err != nil {
			return err
		}
		err = r.finish(0)
		r.claims[0] = HarnessTurnClaim{}
		if !live {
			if !errors.Is(err, ErrWorkerEpochMismatch) {
				return fmt.Errorf("expected stale commit rejection, got %v", err)
			}
			return nil
		}
		return err
	case "redeliver":
		ref := r.refs[0]
		claim, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID}, "late", time.Now().Add(time.Minute))
		if !errors.Is(err, ErrNotFound) && (err != nil || claim.Lease.Epoch != 0 || (claim.State != "completed" && claim.State != HarnessInterrupted)) {
			return fmt.Errorf("stale delivery state=%s epoch=%d: %v", claim.State, claim.Lease.Epoch, err)
		}
		r.replay = false
	case "rescan":
		turns, err := r.store.ListDispatchableHarnessTurns(ctx, 10)
		if err != nil || len(turns) != 1 || turns[0].Ref.UUID != r.refs[1].UUID {
			return fmt.Errorf("expected second turn from outbox, got %d: %v", len(turns), err)
		}
		return r.store.MarkHarnessTurnPublished(ctx, turns[0].Ref)
	case "claimNext":
		return r.claim(1)
	case "finishNext":
		return r.finish(1)
	default:
		return fmt.Errorf("unknown command %q", c.Op)
	}
	return nil
}

func (r *queueCancelReplay) observe() (queueCancelState, error) {
	ctx := r.t.Context()
	s := queueCancelState{Ticket: r.claims[0].Lease.Epoch != 0, Replay: r.replay, Snapshot: r.snapshot != nil}
	ref := r.refs[0]
	session, found, err := r.store.GetSessionByUUID(ctx, ref.WorkspaceUUID, ref.SessionUUID)
	if err != nil || !found {
		return s, fmt.Errorf("session found=%t: %v", found, err)
	}
	s.Status = session.Status
	var usage int
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='agent.message'),count(*) FILTER(WHERE event_type='user.interrupt'),count(*) FILTER(WHERE event_type='session.status_idle'),count(*) FILTER(WHERE event_type='session.usage') FROM session_events WHERE session_uuid=$1`, ref.SessionUUID).Scan(&s.Replies, &s.Interrupts, &s.Idle, &usage)
	if err != nil {
		return s, err
	}
	if usage != s.Idle {
		return s, fmt.Errorf("idle=%d usage=%d replies=%d interrupts=%d", s.Idle, usage, s.Replies, s.Interrupts)
	}
	for i, phase := range []*string{&s.First, &s.Second} {
		ref := r.refs[i]
		if _, ok, err := r.store.FindDispatchableHarnessTurn(ctx, ref); err != nil {
			return s, err
		} else if ok {
			s.Dispatch += i + 1
		}
		*phase, err = r.phase(ref)
		if err != nil {
			return s, err
		}
	}
	return s, nil
}

func (r *queueCancelReplay) phase(ref HarnessTurnRef) (string, error) {
	ctx := r.t.Context()
	turn, found, err := r.store.FindHarnessTurn(ctx, ref)
	if err != nil {
		return "", err
	}
	if found {
		if turn.State == harnessTurnClaimed {
			return r.store.HarnessTurnState(ctx, ref)
		}
		if turn.PublishedAt != nil {
			return "published", nil
		}
		return turn.State, nil
	}
	var replied, processed bool
	err = r.database.QueryRowContext(ctx, `SELECT processed_at IS NOT NULL, EXISTS(SELECT 1 FROM session_events WHERE session_uuid=$1 AND external_id=$2 AND event_type='agent.message') FROM session_events WHERE session_uuid=$1 AND uuid=$3`, ref.SessionUUID, "sevt_reply_"+ref.UUID, ref.UUID).Scan(&processed, &replied)
	if err != nil || !processed {
		return "", fmt.Errorf("removed input processed=%t: %v", processed, err)
	}
	if replied {
		return "completed", nil
	}
	return HarnessInterrupted, nil
}

func TestHarnessQueueCancelConcurrentPostgres(t *testing.T) {
	r := queueCancelReplay{t: t}
	r.init()
	if err := r.claim(0); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() { <-start; result <- r.finish(0) }()
	close(start)
	interruptErr := r.interrupt("")
	commitErr := <-result
	if interruptErr != nil {
		t.Fatal(interruptErr)
	}
	s, err := r.observe()
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case errors.Is(commitErr, ErrWorkerEpochMismatch):
		if s.Idle != 1 || s.Interrupts != 1 || s.First != HarnessInterrupted || s.Dispatch != 2 || s.Second != "queued" || s.Status != "running" || s.Replies != 0 {
			t.Fatalf("interrupt won: %+v", s)
		}
	case commitErr == nil:
		if s.Idle != 1 || s.Interrupts != 1 || s.First != "completed" || s.Second != HarnessInterrupted || s.Status != "idle" || s.Dispatch != 0 || s.Replies != 1 {
			t.Fatalf("commit won: %+v", s)
		}
	default:
		t.Fatal(commitErr)
	}
}
