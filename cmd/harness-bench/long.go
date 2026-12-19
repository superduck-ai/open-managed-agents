package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func (s *simulator) longModel(w http.ResponseWriter, r *http.Request, t *trial, msgs []message) bool {
	if t.Fault != "F13" && !strings.HasPrefix(t.Fault, "F12") {
		return false
	}
	raw, _ := json.Marshal(msgs)
	text := string(raw)

	if t.Fault == "F13" {
		child := "RESULT-" + t.ID
		switch {
		case strings.Count(text, child) == 1 && strings.Contains(text, "tool_result"):
			s.sendAnswer(w, r, t, t.ID, t.Expected[0])
		case strings.Contains(string(msgs[0].Content), "CHILD-"+t.Inputs[0]):
			select {
			case <-t.queued:
				s.sendAnswer(w, r, t, t.ID, child)
			case <-r.Context().Done():
			case <-t.gate:
			}
		case !strings.Contains(text, "tool_use"):
			sendToolReply(w, t, 0)
		default:
			s.log.fail(errors.New("missing or repeated child result"))
			w.WriteHeader(400)
		}
		return true
	}
	summary := "SUMMARY-" + t.Inputs[0]
	switch {
	case strings.Contains(text, "CONTEXT CHECKPOINT COMPACTION") && strings.Contains(text, t.Expected[0]):
		s.log.add("observations", t.ID, "summary request")
		t.attempts.Add(1)
		t.events <- probe.Event{Point: "summary"}
		if t.Fault == "F12-before" && !t.barrier(r.Context()) {
			return true
		}
		s.sendAnswer(w, r, t, t.ID, summary)
	case strings.Count(text, summary) == 1 && strings.Count(text, t.Inputs[1]) == 1 && !strings.Contains(text, t.Expected[0]):
		s.log.add("observations", t.ID, "summary and pending input matched")
		s.sendAnswer(w, r, t, t.ID, t.Expected[1])
	case strings.Contains(text, t.Inputs[1]):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`)
	default:
		s.sendAnswer(w, r, t, t.ID, t.Expected[0])
	}
	return true
}

func (b *bench) longTask(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	if t.Fault == "F13" {
		return b.parentWake(ctx, t, s, id)
	}
	if !strings.HasPrefix(t.Fault, "F12") {
		return b.infrastructure(ctx, t, s, id)
	}
	var zero time.Time
	first, err := t.wait(ctx, "F07", 20*time.Second)
	if err != nil {
		return zero, err
	}
	prior, err := b.readWatermark(ctx, t, first)
	if err != nil || !prior.Exists || prior.TailSeq == 0 || prior.CheckpointSeq != 0 {
		return zero, errors.Join(err, errors.New("missing clean history"))
	}
	next, err := b.submit(ctx, "/v1/sessions/"+s.ExternalID, t.Inputs[1])
	if err != nil {
		return zero, err
	}
	owner, err := t.wait(ctx, "claim", 20*time.Second)
	if err != nil {
		return zero, err
	}
	if _, err = t.wait(ctx, "summary", 20*time.Second); err != nil {
		return zero, err
	}
	after := t.Fault == "F12-after"
	if after {
		hit, e := t.wait(ctx, t.Fault, 10*time.Second)
		if e != nil || hit.PID != owner.PID || hit.Lease != owner.Lease {
			return zero, errors.Join(e, errors.New("wrong checkpoint owner"))
		}
	}
	if err = b.watermark(ctx, t, owner, after, prior.TailSeq); err != nil {
		return zero, err
	}
	p := b.children[owner.PID]
	if p == nil {
		return zero, errors.New("missing owner")
	}
	if err = p.stop(); err != nil {
		return zero, err
	}
	at := time.Now()
	delete(b.children, owner.PID)
	b.sim.log.add("faults", t.ID, owner)
	t.release()
	if !b.recoveryOnly {
		if err = b.canary(ctx, t, 0); err != nil {
			return at, err
		}
	}
	replacement, err := t.redelivery(ctx, owner, "claim")
	if err != nil {
		return at, err
	}
	if err = b.start(ctx, p.name); err != nil {
		return at, err
	}
	if err = b.verify(ctx, t, s, []string{id, next}); err != nil {
		return at, err
	}
	if after && t.attempts.Load() != 1 || !after && t.attempts.Load() != 2 {
		return at, fmt.Errorf("unexpected summary requests: %d", t.attempts.Load())
	}
	return at, b.watermark(ctx, t, replacement, true, prior.TailSeq)
}

func (b *bench) readWatermark(ctx context.Context, t *trial, e probe.Event) (db.HarnessThreadWatermark, error) {
	ref := e.Lease.Ref
	wm, err := b.database.HarnessConversation(db.HarnessTurnLease{Ref: ref}).LoadWatermark(ctx, cloudharness.ThreadID(ref.SessionUUID))
	b.sim.log.add("observations", t.ID, wm)
	return wm, err
}
func (b *bench) watermark(ctx context.Context, t *trial, e probe.Event, saved bool, prefix int64) error {
	wm, err := b.readWatermark(ctx, t, e)
	if err != nil {
		return err
	}
	if !wm.Exists {
		return fmt.Errorf("wrong checkpoint %+v", wm)
	}
	if !saved {
		if wm.CheckpointSeq != 0 || wm.CompactedThroughSeq != 0 {
			return fmt.Errorf("wrong checkpoint %+v", wm)
		}
		return nil
	}
	if wm.CompactedThroughSeq != prefix || wm.CheckpointSeq <= prefix {
		return fmt.Errorf("wrong checkpoint %+v", wm)
	}
	ref := e.Lease.Ref
	summary, err := b.database.HarnessConversation(db.HarnessTurnLease{Ref: ref}).LoadLatestCompactionSummaryUpTo(ctx, cloudharness.ThreadID(ref.SessionUUID), nil)
	if err != nil || summary == nil || summary.Summary != compaction.FrameSummary("SUMMARY-"+t.Inputs[0]) {
		return errors.Join(err, fmt.Errorf("wrong checkpoint summary %+v", summary))
	}
	return nil
}

func (b *bench) parentWake(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	parent, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	err = poll(ctx, 15*time.Second, func() (bool, error) {
		state, e := b.database.HarnessTurnState(ctx, parent.Lease.Ref)
		return state == db.HarnessWaitingSubagent, e
	})
	if err != nil {
		return zero, err
	}
	var child probe.Event
	for child.Lease.Ref.UUID == "" || child.Lease.Ref.UUID == parent.Lease.Ref.UUID {
		child, err = t.wait(ctx, "claim", 15*time.Second)
		if err != nil {
			return zero, err
		}
	}
	close(t.queued)
	hit, err := t.wait(ctx, "F13", 25*time.Second)
	if err != nil {
		return zero, err
	}
	wakes, err := b.database.ListReadyHarnessInputs(ctx, 64)
	if err != nil {
		return zero, err
	}
	b.sim.log.add("observations", t.ID, wakes)
	p := b.children[hit.PID]
	if p == nil || len(wakes) != 1 || wakes[0].InputUUID != child.Lease.Ref.UUID || wakes[0].Kind != db.HarnessSubagentResult || wakes[0].Turn.UUID != parent.Lease.Ref.UUID || hit.Lease.Ref.UUID != parent.Lease.Ref.UUID {
		return zero, errors.New("wrong pending parent wake")
	}
	if err = p.stop(); err != nil {
		return zero, err
	}
	at := time.Now()
	delete(b.children, hit.PID)
	b.sim.log.add("faults", t.ID, hit)
	t.release()
	if err = b.start(ctx, p.name); err != nil {
		return at, err
	}
	if err = b.canary(ctx, t, 0); err != nil {
		return at, err
	}
	other, err := t.wait(ctx, "F13", 25*time.Second)
	if err != nil || other.PID == hit.PID || other.Lease.Ref != hit.Lease.Ref {
		return at, errors.Join(err, errors.New("missing replacement wake publisher"))
	}
	return at, b.verify(ctx, t, s, []string{id})
}

func checkChild(id string, events []event) error {
	var use string
	var created, received, complete bool
	for _, e := range events {
		switch e.Type {
		case "agent.tool_use":
			if use != "" || e.ID == "" {
				return errors.New("invalid delegation")
			}
			use = e.ID
		case "session.thread_created":
			if created || use == "" {
				return errors.New("invalid child thread")
			}
			created = true
		case "agent.thread_message_received":
			if !created || received {
				return errors.New("invalid child delivery")
			}
			received = true
		case "agent.tool_result":
			if !received || complete || e.Failed || e.ToolUse != use || len(e.Content) != 1 || strings.Count(e.Content[0].Text, "RESULT-"+id) != 1 {
				return errors.New("invalid child result")
			}
			complete = true
		case "agent.message":
			if !complete {
				return errors.New("premature parent answer")
			}
		}
	}
	if !complete {
		return errors.New("missing child result")
	}
	return nil
}
