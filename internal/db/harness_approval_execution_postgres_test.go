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
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type approvalExecutionState struct {
	Decision  string `json:"decision"`
	Offered   bool   `json:"offered"`
	Snapshot  bool   `json:"snapshot"`
	Call      string `json:"call"`
	Cancelled bool   `json:"cancelled"`
	Ticket    bool   `json:"ticket"`
	Late      bool   `json:"late"`
	Next      bool   `json:"next"`
}

type approvalExecutionReplay struct {
	t        *testing.T
	store    *DB
	database *sql.DB
	ref      HarnessTurnRef
	scope    SandboxToolCallScope
	useID    string
	next     HarnessTurnRef
	item     *HarnessToolExecution
	callID   string
	attempt  int
	ticket   bool
	late     bool
}

func TestHarnessTraceApprovalExecution(t *testing.T) {
	RunHarnessTraces(t, "approvalExecution", func(t *testing.T, source, data []byte) error {
		r := approvalExecutionReplay{t: t}
		return harnesstrace.Replay("approvalExecution", source, data, r.apply, r.observe)
	})
}

func (r *approvalExecutionReplay) init() {
	ctx, database, store, c := newHarnessControlTurn(r.t)
	r.database, r.store, r.ref = database, store, c.Lease.Ref
	r.scope = SandboxToolCallScope{OrganizationUUID: r.ref.OrganizationUUID, WorkspaceUUID: r.ref.WorkspaceUUID, CodeSessionID: c.CodeSession.ExternalID, ThreadID: "root", SandboxUUID: uuid.NewString()}
	execClaimTest(r.t, ctx, database, `INSERT INTO environment_sandboxes(uuid,external_id,organization_uuid,workspace_uuid,environment_uuid,environment_external_id,code_session_uuid,provider,template,provider_sandbox_id,state) SELECT $1,'sandbox_trace',organization_uuid,workspace_uuid,environment_uuid,environment_external_id,uuid,'e2b','test','trace-provider','running' FROM code_sessions WHERE uuid=$2`, r.scope.SandboxUUID, c.CodeSession.UUID)
	r.useID = r.park(c, "first")
}

func (r *approvalExecutionReplay) park(c HarnessTurnClaim, suffix string) string {
	ctx := r.t.Context()
	calls := []harness.ToolCall{
		{ID: harness.ToolCallID("toolu_peer_" + suffix), Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: harness.ToolCallID("toolu_ask_" + suffix), Name: "Read", Arguments: `{"file_path":"/tmp/b"}`},
	}
	now := time.Now().UTC()
	id := maevents.ToolUseEventID(c.CodeSession.ExternalID, string(calls[1].ID), "")
	use := SessionEvent{UUID: uuid.NewString(), ExternalID: id, EventType: "agent.tool_use", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"name":"read","evaluated_permission":"ask"}`)}
	if _, err := r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelStart, nil, nil); err != nil {
		r.t.Fatal(err)
	}
	_, err := r.store.RecordHarnessModelEvents(ctx, c.Lease, c.CodeSession, HarnessModelEnd, []SessionEvent{use}, &HarnessModelCompletion{UserText: "read", Message: harness.AssistantMessage{Calls: calls}, Pending: harness.ApprovalWork{Calls: calls, ApprovalIDs: []harness.ToolCallID{calls[1].ID}}})
	if err != nil {
		r.t.Fatal(err)
	}
	return id
}

func (r *approvalExecutionReplay) confirm(decision string) error {
	e := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), EventType: "user.tool_confirmation", ToolUseID: &r.useID, CreatedAt: time.Now().UTC(), Payload: json.RawMessage(fmt.Sprintf(`{"tool_use_id":%q,"result":%q}`, r.useID, decision))}
	_, err := r.store.AppendSessionUserEvents(r.t.Context(), r.ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{e}, nil, nil, nil)
	return err
}

func (r *approvalExecutionReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	switch c.Op {
	case "init":
		r.init()
	case "grant":
		return r.confirm("allow")
	case "deny":
		return r.confirm("deny")
	case "interrupt":
		_, err := r.store.AppendSessionUserEvents(ctx, r.ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil)
		return err
	case "nextTurn":
		r.next = appendHarnessTestInput(r.t, r.store, r.ref.SessionUUID, harnessControlSessionID, "sevt_approval_next")
		claim, err := r.store.ClaimHarnessTurn(ctx, r.next, HarnessTurnDelivery{InputUUID: r.next.UUID}, "next", time.Now().Add(time.Minute))
		if err != nil {
			return err
		}
		r.park(claim, "next")
	case "lateChoice":
		state, err := r.observe()
		if err != nil {
			return err
		}
		decision := "allow"
		if state.Decision == "allow" {
			decision = "deny"
		}
		err = r.confirm(decision)
		if !errors.Is(err, ErrSessionToolUseNotPending) && !errors.Is(err, ErrSessionToolConfirmationInvalid) {
			return fmt.Errorf("stale choice returned %v", err)
		}
		r.late = true
	case "inspect":
		items, err := r.store.ListDispatchableHarnessToolExecutions(ctx, 10)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.CallID == "toolu_ask_first" {
				r.item = &item
				r.scope.CallID = item.ToolUUID
				return nil
			}
		}
		return errors.New("missing approved tool")
	case "accept":
		if r.item == nil {
			return errors.New("missing snapshot")
		}
		item := r.item
		r.item = nil
		result, err := r.store.DispatchHarnessSandboxToolCall(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, SandboxToolCallSubmission{Scope: r.scope, Tool: "read", Input: item.Arguments, Timeout: time.Minute, QueueTimeout: time.Minute})
		if err != nil {
			return err
		}
		if result.Status == HarnessToolExecutionReady {
			r.callID = result.Call.UUID
		}
	case "claim":
		calls, err := r.store.ClaimSandboxToolCalls(ctx, r.scope, 2)
		if err != nil || len(calls) != 1 || calls[0].UUID != r.callID {
			return fmt.Errorf("claimed %d calls: %v", len(calls), err)
		}
		r.ticket = true
		r.attempt = calls[0].Attempt
	case "begin", "stop", "finish":
		report := SandboxToolCallReport{Scope: r.scope, CallUUID: r.callID, Attempt: r.attempt, Event: "started"}
		if c.Op == "stop" {
			report.Event, report.Reason = "interrupted", "stop_requested"
		}
		if c.Op == "finish" {
			report.Event = "succeeded"
			report.Result = json.RawMessage(`{"content":[]}`)
		}
		r.ticket = false
		_, err := r.store.ReportSandboxToolCall(ctx, report)
		return err
	default:
		return errors.New("invalid approval action")
	}
	return nil
}

func (r *approvalExecutionReplay) observe() (approvalExecutionState, error) {
	ctx := r.t.Context()
	s := approvalExecutionState{Snapshot: r.item != nil, Call: "none", Ticket: r.ticket, Late: r.late}
	var dispatch string
	err := r.database.QueryRowContext(ctx, `SELECT decision,dispatch_state FROM harness_tool_calls WHERE session_uuid=$1 AND execution_turn_uuid=$2 AND call_id='toolu_ask_first'`, r.ref.SessionUUID, r.ref.UUID).Scan(&s.Decision, &dispatch)
	if err != nil {
		return s, err
	}
	s.Cancelled = dispatch == "cancelled"
	items, err := r.store.ListDispatchableHarnessToolExecutions(ctx, 10)
	if err != nil {
		return s, err
	}
	for _, item := range items {
		if item.CallID == "toolu_ask_first" {
			s.Offered = true
		}
		if item.CallID == "toolu_ask_next" {
			return s, errors.New("next choice incorrectly authorized")
		}
	}
	if r.next.UUID != "" {
		state, err := r.store.HarnessTurnState(ctx, r.next)
		if err != nil {
			return s, err
		}
		s.Next = state == HarnessWaitingChoice
	}
	if r.callID != "" {
		call, err := r.store.GetSandboxToolCallByUUID(ctx, r.ref.OrganizationUUID, r.ref.WorkspaceUUID, r.callID)
		if err != nil {
			return s, err
		}
		s.Call = call.State
	}
	return s, nil
}

func TestHarnessApprovalExecutionConcurrentPostgres(t *testing.T) {
	r := approvalExecutionReplay{t: t}
	r.init()
	start := make(chan struct{})
	allowed := make(chan error, 1)
	go func() { <-start; allowed <- r.confirm("allow") }()
	close(start)
	denyErr := r.confirm("deny")
	allowErr := <-allowed
	s, err := r.observe()
	if err != nil {
		t.Fatal(err)
	}
	winner, loser := allowErr, denyErr
	if s.Decision == "deny" {
		winner, loser = denyErr, allowErr
	}
	if winner != nil || (!errors.Is(loser, ErrSessionToolConfirmationInvalid) && !errors.Is(loser, ErrSessionToolUseNotPending)) || s.Offered != (s.Decision == "allow") {
		t.Fatalf("approval race state=%+v allow=%v deny=%v", s, allowErr, denyErr)
	}
}
