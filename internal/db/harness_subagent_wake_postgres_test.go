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

type subagentWakeState struct {
	Phase     string `json:"phase"`
	Child     string `json:"child"`
	Tool      bool   `json:"tool"`
	Inline    bool   `json:"inline"`
	Pending   string `json:"pending"`
	Sent      string `json:"sent"`
	Retry     bool   `json:"retry"`
	Late      bool   `json:"late"`
	StalePark bool   `json:"stalePark"`
	Resumed   int    `json:"resumed"`
}

type subagentWakeReplay struct {
	t                      *testing.T
	store                  *DB
	parent, child          HarnessTurnClaim
	sent                   HarnessWake
	retry, late, stalePark bool
	resumed                int
}

func TestHarnessTraceSubagentWake(t *testing.T) {
	RunHarnessTraces(t, "subagentWake", func(t *testing.T, source, data []byte) error {
		r := subagentWakeReplay{t: t}
		return harnesstrace.Replay("subagentWake", source, data, r.apply, r.observe)
	})
}

func (r *subagentWakeReplay) init() {
	t := r.t
	ctx, _, store, root := newHarnessControlTurn(t)
	r.store = store
	ref := root.Lease.Ref
	calls := []harness.ToolCall{
		{ID: "toolu_delegate", Name: "subagent", Arguments: `{"description":"Research","prompt":"Inspect"}`},
		{ID: "toolu_read", Name: "Read", Arguments: `{"file_path":"/tmp/x"}`},
	}
	if _, err := store.RecordHarnessModelEvents(ctx, root.Lease, root.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, root.Lease, root.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Delegate and read", Message: harness.AssistantMessage{Calls: calls}, Pending: harness.ToolWork{Calls: calls},
	}); err != nil {
		t.Fatal(err)
	}
	claim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, claim.Task.UUID, claim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.StartHarnessSubagent(ctx, claim.Lease, claim.CodeSession, tool, HarnessDelegation{AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Research"}`), Prompt: "Inspect"}); err != nil {
		t.Fatal(err)
	}
	r.parent = claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	r.child = claimDispatchedChildTurn(t, store, tool.UUID)
}

func (r *subagentWakeReplay) settleRead(retry bool) error {
	settlement, err := r.store.SettleWaitingHarnessTool(r.t.Context(), harnessControlSessionID, r.parent.Lease.Ref, r.parent.Task.ToolUUID, sessioncontract.HarnessToolResult{Text: "read-result"}, nil)
	if err != nil {
		return err
	}
	if retry {
		if settlement.Status != HarnessToolEventIgnored && settlement.Status != HarnessToolEventNeedsWake {
			return fmt.Errorf("duplicate settlement: %s", settlement.Status)
		}
	} else if settlement.Status != HarnessToolEventSettled {
		return fmt.Errorf("tool not settled: %s", settlement.Status)
	}
	return nil
}

func (r *subagentWakeReplay) childResult(op string) error {
	ctx := r.t.Context()
	child := r.child
	phase := HarnessModelRejected
	completion := &HarnessModelCompletion{RejectReason: "policy blocked"}
	if op == "failChild" {
		if _, err := r.store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, nil, nil); err != nil {
			return err
		}
		phase = HarnessModelTerminalError
		completion = nil
	}
	_, err := r.store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, phase, nil, completion)
	return err
}

func (r *subagentWakeReplay) resume(duplicate bool) error {
	ctx := r.t.Context()
	ref := r.parent.Lease.Ref
	task, _, err := r.store.HarnessTurnTask(ctx, ref)
	if err != nil {
		return err
	}
	if r.sent.Kind != "" {
		wakeRef := ref
		wakeRef.UUID = r.sent.InputUUID
		resolved, found, err := r.store.HarnessResumeWork(ctx, wakeRef, r.sent.Kind)
		if err != nil || !found || resolved != task {
			return fmt.Errorf("wake resolution found=%t task=%+v: %v", found, resolved, err)
		}
	}
	if task.Kind != HarnessModelTask {
		return fmt.Errorf("unexpected task %s", task.Kind)
	}
	claim, err := r.store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: r.sent.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind}, uuid.NewString(), time.Now().Add(time.Minute))
	if duplicate {
		var conflict *HarnessClaimConflict
		if !errors.As(err, &conflict) || conflict.RemainingLease <= 0 {
			return fmt.Errorf("duplicate model claim: %v", err)
		}
		return nil
	}
	if err != nil || claim.State != "running" {
		return fmt.Errorf("model claim state=%s: %v", claim.State, err)
	}
	r.resumed++
	return nil
}

func (r *subagentWakeReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		r.init()
	case "park", "latePark":
		err := r.store.ParkHarnessTool(ctx, r.parent.Lease, r.parent.Task.ToolUUID)
		if c.Op == "park" {
			return err
		}
		if !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("late park: %v", err)
		}
		r.stalePark = true
	case "report":
		finishHarnessSubagentModel(r.t, r.store, r.child, "child report")
	case "failChild", "reject":
		return r.childResult(c.Op)
	case "settleTool", "retryTool":
		r.retry = c.Op == "retryTool"
		return r.settleRead(r.retry)
	case "publish":
		wakes, err := r.store.ListReadyHarnessInputs(ctx, 10)
		if err != nil || len(wakes) != 1 {
			return fmt.Errorf("pending wakes=%d: %v", len(wakes), err)
		}
		r.sent = wakes[0]
		return r.store.MarkHarnessInputPublished(ctx, r.sent)
	case "resume", "duplicate":
		r.late = c.Op == "duplicate"
		return r.resume(r.late)
	case "interrupt":
		_, err := r.store.AppendSessionUserEvents(ctx, r.parent.Lease.Ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
		return err
	case "lateResult":
		if err := r.childResult("reject"); !errors.Is(err, ErrWorkerEpochMismatch) {
			return fmt.Errorf("late child write: %v", err)
		}
		if err := r.settleRead(true); err != nil {
			return err
		}
		if r.sent.Kind != "" {
			ref := r.sent.Turn
			ref.UUID = r.sent.InputUUID
			if _, found, err := r.store.HarnessResumeWork(ctx, ref, r.sent.Kind); err != nil || found {
				return fmt.Errorf("cancelled wake found=%t: %v", found, err)
			}
		}
		r.late = true
	default:
		return errors.New("unknown subagent action")
	}
	return nil
}

func (r *subagentWakeReplay) observe() (subagentWakeState, error) {
	ctx := r.t.Context()
	s := subagentWakeState{Sent: r.sent.Kind, Retry: r.retry, Late: r.late, StalePark: r.stalePark, Resumed: r.resumed}
	ref := r.parent.Lease.Ref
	row, found, err := NewCloudHarnessMapper(r.store.mapperDB).Find(ctx, ref)
	if err != nil || !found {
		return s, fmt.Errorf("parent found=%t: %v", found, err)
	}
	s.Phase = row.State
	switch row.State {
	case HarnessWaitingTool:
		s.Phase = "waitingTool"
	case HarnessWaitingSubagent:
		s.Phase = "waitingChild"
	case "pending":
		if row.TaskKind == HarnessModelTask {
			s.Phase = "ready"
		}
	case "running":
		if row.TaskKind == HarnessModelTask {
			s.Phase = "model"
		}
	}
	tools, err := r.store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 2 {
		return s, fmt.Errorf("batch size=%d: %v", len(tools), err)
	}
	s.Tool = tools[1].Result != nil && *tools[1].Result == "read-result"
	s.Child, err = r.store.HarnessTurnState(ctx, r.child.Lease.Ref)
	if err != nil {
		return s, err
	}
	if s.Child == "completed" {
		s.Child = "reported"
		if tools[0].Failed {
			s.Child = "rejected"
		}
	}
	if (s.Child == "running") != (tools[0].Result == nil) {
		return s, errors.New("child and parent report disagree")
	}
	s.Inline = s.Tool && row.ResumeInputUUID == nil
	wakes, err := r.store.ListReadyHarnessInputs(ctx, 10)
	if err != nil || len(wakes) > 1 {
		return s, fmt.Errorf("unexpected wakes %d: %v", len(wakes), err)
	}
	if len(wakes) == 1 {
		w := wakes[0]
		if w.Turn != ref || row.ResumeInputUUID == nil || w.InputUUID != *row.ResumeInputUUID {
			return s, errors.New("invalid wake identity")
		}
		s.Pending = w.Kind
	}
	return s, nil
}

func TestHarnessSubagentWakeConcurrentPostgres(t *testing.T) {
	r := subagentWakeReplay{t: t}
	r.init()
	if err := r.apply(harnesstrace.Command{Op: "park"}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	result := make(chan error, 1)
	go func() { <-start; result <- r.childResult("reject") }()
	close(start)
	toolErr := r.settleRead(false)
	childErr := <-result
	if childErr != nil || toolErr != nil {
		t.Fatalf("rejection=%v read=%v", childErr, toolErr)
	}
	s, err := r.observe()
	if err != nil || s.Phase != "ready" || !s.Tool || s.Child != "rejected" || (s.Pending != HarnessToolResult && s.Pending != HarnessSubagentResult) {
		t.Fatalf("joined state=%+v err=%v", s, err)
	}
	for _, op := range []string{"publish", "resume", "duplicate"} {
		if err := r.apply(harnesstrace.Command{Op: op}); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
}
