//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type compactionQueueState struct {
	Phase    string `json:"phase"`
	Second   string `json:"second"`
	Dispatch bool   `json:"dispatch"`
	More     bool   `json:"more"`
	Attempts int    `json:"attempts"`
	Stale    bool   `json:"stale"`
	Probed   bool   `json:"probed"`
	Writes   int    `json:"writes"`
	Cutoff   int    `json:"cutoff"`
	Resumed  int    `json:"resumed"`
}

type compactionQueueReplay struct {
	queueCancelReplay
	old          HarnessTurnClaim
	more, probed bool
	attempts     int
	terminal     string
}

func TestHarnessTraceCompactionQueue(t *testing.T) {
	RunHarnessTraces(t, "compactionQueue", func(t *testing.T, source, data []byte) error {
		r := compactionQueueReplay{queueCancelReplay: queueCancelReplay{t: t}}
		return harnesstrace.Replay("compactionQueue", source, data, r.apply, r.observe)
	})
}

func (r *compactionQueueReplay) prepare(more bool) error {
	ctx := r.t.Context()
	r.more = more
	c := r.claims[0]
	now := time.Now().UTC()
	reply := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_compact_reply", EventType: "agent.message", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"content":[{"type":"text","text":"answer"}]}`)}
	events := []SessionEvent{reply}
	completion := HarnessModelCompletion{Message: historyAssistant("answer"), UserText: "read", Compact: true, PreCompactionTokens: 160000}
	if more {
		calls := []harness.ToolCall{{ID: "toolu_read", Name: "Read", Arguments: `{"file_path":"/tmp/x"}`}}
		completion.Message = toolCallAssistantMessage(calls...)
		completion.Pending = harness.ToolWork{Calls: calls}
		events = nil
	}
	_, err := r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelEnd, events, &completion)
	if err != nil || !more {
		return err
	}
	tool := claimNextHarnessTask(r.t, r.store, r.refs[0], HarnessToolTask)
	_, err = r.store.FinishHarnessTool(ctx, harnessControlSessionID, tool.Lease, tool.Task.UUID, sessioncontract.HarnessToolResult{Text: "result"}, nil)
	return err
}

func (r *compactionQueueReplay) startTask(kind string) error {
	ctx := r.t.Context()
	ref := r.refs[0]
	task, _, err := r.store.HarnessTurnTask(ctx, ref)
	if err != nil || task.Kind != kind {
		return fmt.Errorf("task kind=%q: %v", task.Kind, err)
	}
	c, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: kind}, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	r.claims[0] = c
	_, err = r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, nil, nil)
	return err
}

func (r *compactionQueueReplay) save(c HarnessTurnClaim, summary string) error {
	_, err := r.store.RecordHarnessModelEvents(r.t.Context(), c.Lease, c.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{CompactionSummary: summary, CompactedThroughSeq: c.Watermark.TailSeq})
	return err
}

func (r *compactionQueueReplay) apply(cmd harnesstrace.Command) error {
	ctx := r.t.Context()
	c := r.claims[0]
	switch cmd.Op {
	case "init":
		r.init()
		return r.claim(0)
	case "textReply", "toolResult":
		return r.prepare(cmd.Op == "toolResult")
	case "probe":
		ref := r.refs[1]
		_, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: ref.UUID}, "early", time.Now().Add(time.Minute))
		var conflict *HarnessClaimConflict
		if !errors.As(err, &conflict) || conflict.Reason != "turn_queued" {
			return fmt.Errorf("early claim: %v", err)
		}
		r.probed = true
	case "claim":
		r.attempts++
		return r.startTask(HarnessCompactionTask)
	case "expire":
		r.old = c
		_, err := r.database.ExecContext(ctx, `UPDATE harness_thread_leases SET expires_at=now()-interval '1 minute' WHERE turn_uuid=$1`, r.refs[0].UUID)
		return err
	case "late":
		if err := r.save(r.old, "stale"); !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("stale summary: %v", err)
		}
		r.old = HarnessTurnClaim{}
	case "save":
		return r.save(c, "current")
	case "failAttempt":
		_, err := r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelError, nil, nil)
		return err
	case "resume":
		if err := r.startTask(HarnessCompactionContinueTask); err != nil {
			return err
		}
		return r.finish(0)
	case "interrupt":
		if c.Task.Kind == HarnessCompactionTask && r.old.Lease.Epoch == 0 {
			row, found, err := NewCloudHarnessMapper(r.store.mapperDB).LockCurrentTurn(ctx, r.refs[0])
			if err != nil {
				return err
			}
			if found && row.State == "running" && row.TurnLeaseMS > 0 && row.WorkerEpoch == c.Lease.Epoch {
				r.old = c
			}
		}
		return r.interrupt(r.refs[0].UUID)
	case "claimNext":
		state, err := r.store.HarnessTurnState(ctx, r.refs[0])
		if err != nil {
			return err
		}
		r.terminal = state
		return r.claim(1)
	case "finishNext":
		return r.finish(1)
	default:
		return errors.New("unknown compaction command")
	}
	return nil
}

func (r *compactionQueueReplay) observe() (compactionQueueState, error) {
	ctx := r.t.Context()
	ref := r.refs[0]
	s := compactionQueueState{Phase: r.terminal, More: r.more, Attempts: r.attempts, Probed: r.probed, Stale: r.old.Lease.Epoch != 0}
	row, found, err := NewCloudHarnessMapper(r.store.mapperDB).LockCurrentTurn(ctx, ref)
	if err != nil || !found {
		return s, fmt.Errorf("turn found=%t: %v", found, err)
	}
	if row.UUID == ref.UUID {
		s.Phase = row.State
		switch {
		case row.State == "running" && row.TaskKind == "":
			s.Phase = "model"
		case row.State == "running" && row.TurnLeaseMS == 0:
			s.Phase = "expired"
		case row.State == "pending" && row.TaskKind == HarnessCompactionContinueTask:
			s.Phase = "resume"
		}
		if row.TaskKind == HarnessCompactionTask {
			s.Attempts = row.Attempts
		}
	} else if row.UUID != r.refs[1].UUID {
		return s, errors.New("unexpected turn")
	}
	s.Second, err = r.phase(r.refs[1])
	if err != nil {
		return s, err
	}
	_, s.Dispatch, err = r.store.FindDispatchableHarnessTurn(ctx, r.refs[1])
	if err != nil {
		return s, err
	}
	var summary, status string
	var nextSeq int
	err = r.database.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM session_events WHERE session_uuid=$1 AND event_type='agent.thread_context_compacted'),
 (SELECT count(*) FROM harness_conversation_history WHERE session_uuid=$1 AND entry_id LIKE '%:continue'),
 (SELECT status FROM sessions WHERE uuid=$1),
 COALESCE((SELECT entry_seq FROM harness_conversation_history WHERE session_uuid=$1 AND entry_id=$2),0),
 COALESCE((SELECT compacted_through_seq FROM harness_thread_hierarchy WHERE session_uuid=$1 LIMIT 1),0),
 COALESCE((SELECT entry_data::jsonb#>>'{content,0,text}' FROM harness_conversation_history WHERE session_uuid=$1 AND entry_kind='user/message' AND entry_data::jsonb#>>'{source,kind}'='compact-checkpoint' ORDER BY entry_seq DESC LIMIT 1),'')`, ref.SessionUUID, r.refs[1].UUID).Scan(&s.Writes, &s.Resumed, &status, &nextSeq, &s.Cutoff, &summary)
	if err != nil {
		return s, err
	}
	if s.Second == "completed" {
		if status != "idle" || nextSeq <= s.Cutoff {
			return s, fmt.Errorf("next input seq=%d cutoff=%d status=%s", nextSeq, s.Cutoff, status)
		}
	} else if status != "running" || nextSeq != 0 {
		return s, fmt.Errorf("premature next input seq=%d status=%s", nextSeq, status)
	}
	if s.Writes > 0 && summary != "current" {
		return s, errors.New("wrong summary persisted")
	}
	return s, nil
}

func TestHarnessCompactionQueueConcurrentPostgres(t *testing.T) {
	r := compactionQueueReplay{queueCancelReplay: queueCancelReplay{t: t}}
	run := func(ops ...string) {
		t.Helper()
		for _, op := range ops {
			if err := r.apply(harnesstrace.Command{Op: op}); err != nil {
				t.Fatalf("%s: %v", op, err)
			}
		}
	}
	run("init", "toolResult", "claim")
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() { <-start; result <- r.save(r.claims[0], "current") }()
	close(start)
	interruptErr := r.interrupt(r.refs[0].UUID)
	saveErr := <-result
	if interruptErr != nil {
		t.Fatal(interruptErr)
	}
	s, err := r.observe()
	if err != nil || s.Phase != HarnessInterrupted || !s.Dispatch || s.Second != "queued" || s.Resumed != 0 {
		t.Fatalf("after interrupt %+v: %v", s, err)
	}
	switch {
	case errors.Is(saveErr, ErrWorkerEpochMismatch):
		if s.Writes != 0 || s.Cutoff != 0 {
			t.Fatalf("interrupt won: %+v", s)
		}
	case saveErr == nil:
		if s.Writes != 1 || s.Cutoff != 3 {
			t.Fatalf("summary won: %+v", s)
		}
	default:
		t.Fatal(saveErr)
	}
	run("claimNext", "finishNext")
	end, err := r.observe()
	if err != nil || end.Second != "completed" || end.Writes != s.Writes || end.Cutoff != s.Cutoff {
		t.Fatalf("after next turn %+v: %v", end, err)
	}
}
