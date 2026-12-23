//go:build integration

package db_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type mainObservation struct {
	Budget   int           `json:"budget"`
	Calls    int64         `json:"calls"`
	Claims   int           `json:"claims"`
	Deferred int           `json:"deferred"`
	Epoch    int64         `json:"epoch"`
	Hydrated int           `json:"hydrated"`
	Live     bool          `json:"live"`
	Msg      string        `json:"msg"`
	Outcome  string        `json:"outcome"`
	Owner    int           `json:"owner"`
	Received []int         `json:"received"`
	Replies  int           `json:"replies"`
	Retry    int           `json:"retry"`
	Stale    bool          `json:"stale"`
	Tickets  map[int]int64 `json:"tickets"`
}

type mainAttempt struct {
	claim    db.HarnessTurnClaim
	process  *traceProcess
	received bool
}

type mainReplay struct {
	t          *testing.T
	store      *db.DB
	database   *sql.DB
	ref        db.HarnessTurnRef
	stream     jetstream.Stream
	consumer   jetstream.Consumer
	msg        jetstream.Msg
	deliveries uint64
	attempts   map[int]*mainAttempt
	state      mainObservation
	provider   *httptest.Server
	calls      atomic.Int64
}

func TestHarnessTraceMain(t *testing.T) {
	db.RunHarnessTraces(t, "harness", func(t *testing.T, source, data []byte) error {
		r := mainReplay{t: t}
		return harnesstrace.Replay("harness", source, data, r.apply, r.observe)
	})
}

func (r *mainReplay) init() error {
	ctx := r.t.Context()
	b, err := r.initBroker()
	if err != nil {
		return err
	}
	if err = r.sendInput(b); err != nil {
		return err
	}
	return r.store.MarkHarnessTurnPublished(ctx, r.ref)
}

func (r *mainReplay) sendInput(b traceBroker) error {
	ref := r.ref
	sender := b.queue.InputSender(db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID})
	return sender.SendToInputQueue(r.t.Context(), cloudharness.InputMessage{GroupID: cloudharness.ThreadID(ref.EffectiveThreadUUID()), Content: cloudharness.NewUserMessage("read", nil)}, ref.UUID)
}

func (r *mainReplay) initBroker() (traceBroker, error) {
	ctx := r.t.Context()
	r.state = mainObservation{Budget: 4, Msg: "ready", Owner: 1, Outcome: "pending"}
	r.attempts = make(map[int]*mainAttempt)
	r.store, r.ref, r.database = db.NewMainTraceFixture(r.t)
	r.provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.calls.Add(1)
		_, _ = io.WriteString(w, traceResult)
	}))
	r.t.Cleanup(r.provider.Close)
	b, err := newTraceBroker(r.t)
	if err != nil {
		return b, err
	}
	r.stream, err = b.js.Stream(ctx, harnessworker.TurnsStreamName)
	if err != nil {
		return b, err
	}
	c, err := r.stream.Consumer(ctx, harnessworker.TurnsConsumerName)
	if err != nil {
		return b, err
	}
	info, err := c.Info(ctx)
	if err != nil {
		return b, err
	}
	cfg := info.Config
	cfg.AckWait = 250 * time.Millisecond
	r.consumer, err = r.stream.UpdateConsumer(ctx, cfg)
	return b, err
}

func (r *mainReplay) fetch() error {
	msg, err := r.consumer.Next(jetstream.FetchMaxWait(3 * time.Second))
	if err != nil {
		return err
	}
	meta, err := msg.Metadata()
	if err != nil {
		return err
	}
	if msg.Headers().Get("Nats-Msg-Id") != r.ref.UUID || meta.NumDelivered <= r.deliveries {
		return fmt.Errorf("unexpected delivery %d for %s", meta.NumDelivered, msg.Headers().Get("Nats-Msg-Id"))
	}
	r.deliveries = meta.NumDelivered
	r.msg = msg
	r.state.Msg = "ready"
	return nil
}

func (r *mainReplay) deliver(op string, w int) error {
	if r.msg == nil {
		if err := r.fetch(); err != nil {
			return err
		}
	}
	claim, err := r.store.ClaimHarnessTurn(r.t.Context(), r.ref, db.HarnessTurnDelivery{InputUUID: r.ref.UUID}, "trace", time.Now().Add(time.Minute))
	if op == "claim" && r.state.Deferred > 0 && r.state.Outcome == "pending" {
		if !errors.Is(err, db.ErrInvalidState) {
			return fmt.Errorf("expected stale original delivery to be rejected, got %v", err)
		}
		task, state, taskErr := r.store.HarnessTurnTask(r.t.Context(), r.ref)
		if taskErr != nil || state != "pending" || task.InputUUID == "" || task.InputUUID == r.ref.UUID {
			return fmt.Errorf("missing deferred retry wake: state=%s err=%v", state, taskErr)
		}
		input := r.ref
		input.UUID = task.InputUUID
		resume, found, resumeErr := r.store.HarnessResumeWork(r.t.Context(), input, db.HarnessTurnRecovery)
		if resumeErr != nil || !found || resume.Ref != r.ref {
			return fmt.Errorf("resolve deferred retry: found=%t err=%v", found, resumeErr)
		}
		claim, err = r.store.ClaimHarnessTurn(r.t.Context(), r.ref, db.HarnessTurnDelivery{InputUUID: resume.InputUUID, TaskUUID: resume.UUID, Kind: resume.Kind}, "trace", time.Now().Add(time.Minute))
	}
	switch op {
	case "busy":
		var conflict *db.HarnessClaimConflict
		if !errors.As(err, &conflict) || conflict.RemainingLease <= 0 {
			return fmt.Errorf("expected lease conflict, got %v", err)
		}
		r.state.Budget--
		return r.nak()
	case "ack":
		if err != nil {
			return err
		}
		if claim.State != "completed" && claim.State != "failed" {
			return fmt.Errorf("unexpected redelivery state %s", claim.State)
		}
		return r.ack()
	}
	if err != nil {
		return err
	}
	p, err := startTraceProcess(r.t, "TestTraceHTTPProcess", "model")
	if err != nil {
		return err
	}
	r.attempts[w] = &mainAttempt{claim: claim, process: p}
	r.state.Claims++
	r.state.Msg = "flight"
	r.state.Hydrated = 0
	if claim.LLMRetry != nil {
		r.state.Hydrated = claim.LLMRetry.Retry
	}
	return p.expect("ready")
}

func (r *mainReplay) nak() error {
	r.state.Msg = "delay"
	return r.msg.NakWithDelay(100 * time.Millisecond)
}

func (r *mainReplay) ack() error {
	r.state.Msg = "acked"
	return r.msg.DoubleAck(r.t.Context())
}

func (r *mainReplay) apply(c harnesstrace.Command) error {
	w := 1
	if len(c.Args) > 0 && c.Args[0] == "2" {
		w = 2
	}
	s := &r.state
	switch c.Op {
	case "init":
		return r.init()
	case "move":
		s.Owner = 3 - s.Owner
		s.Budget--
	case "expire":
		for _, a := range r.attempts {
			if a.claim.Lease.Epoch == s.Epoch {
				s.Budget--
			}
		}
		_, err := r.database.ExecContext(r.t.Context(), `UPDATE harness_thread_leases SET expires_at=now()-interval '1 minute' WHERE turn_uuid=$1`, r.ref.UUID)
		return err
	case "wake", "redeliver":
		if c.Op == "redeliver" && s.Live {
			s.Budget--
		}
		return r.fetch()
	case "delayedNak":
		return r.nak()
	case "claim", "busy":
		if w != s.Owner {
			return errors.New("wrong shard owner")
		}
		return r.deliver(c.Op, w)
	case "ack":
		if s.Msg == "ready" {
			return r.deliver(c.Op, s.Owner)
		}
		return r.ack()
	default:
		return r.runAttempt(c.Op, w)
	}
	return nil
}

func (r *mainReplay) runAttempt(op string, w int) error {
	a := r.attempts[w]
	if a == nil {
		return errors.New("missing worker")
	}
	claim := a.claim
	ctx := r.t.Context()
	if op == "response" || op == "deferRetry" || op == "failTurn" {
		if _, err := r.store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, db.HarnessModelStart, nil, nil); err != nil {
			return err
		}
	}
	switch op {
	case "response":
		if err := a.process.in.Encode(r.provider.URL); err != nil {
			return err
		}
		if err := a.process.expect(traceResult); err != nil {
			return err
		}
		a.received = true
		return nil
	case "crash":
		r.state.Budget--
	default:
		err := r.finish(op, a)
		if op == "lostLease" {
			if !errors.Is(err, db.ErrWorkerEpochMismatch) {
				return fmt.Errorf("late write expected epoch mismatch, got %v", err)
			}
		} else if err != nil {
			return err
		}
	}
	delete(r.attempts, w)
	return a.process.stop(op == "crash")
}

func (r *mainReplay) finish(op string, a *mainAttempt) error {
	c := a.claim
	s := &r.state
	phase := db.HarnessModelRejected
	completion := &db.HarnessModelCompletion{RejectReason: "policy blocked"}
	var events []db.SessionEvent
	switch {
	case op == "deferRetry":
		phase = db.HarnessModelDeferRetry
		completion = &db.HarnessModelCompletion{DeferredRetry: &db.HarnessLLMRetryState{TurnUUID: r.ref.UUID, TaskUUID: c.Task.UUID, StepNumber: c.StepNumber, Provider: "anthropic", PolicyKey: "policy-a", RetryID: "rid", Retry: s.Hydrated + 1}}
		s.Budget--
		s.Deferred++
		if s.Msg == "flight" {
			s.Msg = "nakPending"
		}
	case op == "failTurn":
		phase = db.HarnessModelTerminalError
		completion = &db.HarnessModelCompletion{ErrorType: "model_rate_limited_error"}
	case a.received:
		phase = db.HarnessModelEnd
		now := time.Now().UTC()
		events = []db.SessionEvent{{UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), EventType: "agent.message", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(traceResult)}}
		completion = &db.HarnessModelCompletion{UserText: "read", Message: cloudharness.TextAssistantMessage("executed")}
		completion.Message.Source = cloudharness.ModelSource("test/model")
	}
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), c.Lease, c.CodeSession, phase, events, completion)
	return err
}

func (r *mainReplay) observe() (mainObservation, error) {
	ctx := r.t.Context()
	s := &r.state
	s.Calls = r.calls.Load()
	s.Tickets = map[int]int64{1: 0, 2: 0}
	s.Received = []int{}
	for w := 1; w <= 2; w++ {
		if a := r.attempts[w]; a != nil {
			s.Tickets[w] = a.claim.Lease.Epoch
			if a.received {
				s.Received = append(s.Received, w)
			}
		}
	}
	info, err := r.stream.Info(ctx)
	if err != nil {
		return *s, err
	}
	if (s.Msg == "acked" && info.State.Msgs != 0) || (s.Msg != "acked" && info.State.Msgs != 1) {
		return *s, fmt.Errorf("stream messages %d", info.State.Msgs)
	}
	err = r.database.QueryRowContext(ctx, `SELECT hts.worker_epoch,coalesce(l.expires_at>now(),false),hts.execution_state,coalesce((hts.llm_retry->>'retry')::int,0) FROM harness_thread_state hts LEFT JOIN harness_thread_leases l ON l.session_uuid=hts.session_uuid AND l.thread_uuid=hts.thread_uuid WHERE hts.execution_input_uuid=$1`, r.ref.UUID).Scan(&s.Epoch, &s.Live, &s.Outcome, &s.Retry)
	if errors.Is(err, sql.ErrNoRows) && s.Claims == 0 {
		err = nil
	}
	if err != nil {
		return *s, err
	}
	if s.Outcome == "running" {
		s.Outcome = "pending"
	}
	var usage, idle int
	err = r.database.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE event_type='agent.message'),count(*) FILTER(WHERE event_type='session.usage'),count(*) FILTER(WHERE event_type='session.status_idle') FROM session_events WHERE session_uuid=$1`, r.ref.SessionUUID).Scan(&s.Replies, &usage, &idle)
	if err != nil {
		return *s, err
	}
	if s.Outcome == "completed" && s.Replies == 0 {
		s.Outcome = "rejected"
	}
	terminal := 0
	if s.Outcome != "pending" {
		terminal = 1
	}
	_, found, err := r.store.FindHarnessTurn(ctx, r.ref)
	if err != nil {
		return *s, err
	}
	if found != (terminal == 0) || usage != terminal || idle != terminal {
		return *s, fmt.Errorf("terminal=%d queued=%t usage=%d idle=%d", terminal, found, usage, idle)
	}
	return *s, nil
}
