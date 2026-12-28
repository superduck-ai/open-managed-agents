//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func claimNextHarnessTask(t *testing.T, store *DB, ref HarnessTurnRef, wantKind string) HarnessTurnClaim {
	t.Helper()
	ctx := t.Context()
	task, state, err := store.HarnessTurnTask(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if state != "pending" || task.Kind != wantKind {
		t.Fatalf("turn task = %+v state=%q, want pending %q", task, state, wantKind)
	}
	claim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{
		InputUUID: task.InputUUID, TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: task.Kind,
	}, "hash-"+task.UUID, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return claim
}

func TestHarnessCompactionFallbackPostgres(t *testing.T) {
	for _, tc := range []struct {
		phase HarnessModelPhase
		state string
	}{
		{HarnessModelTerminalError, "failed"},
		{HarnessModelEnd, "completed"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			ctx, _, store, initial := newHarnessControlTurn(t)
			ref := initial.Lease.Ref
			record := func(claim HarnessTurnClaim, phase HarnessModelPhase, completion *HarnessModelCompletion) {
				t.Helper()
				var events []SessionEvent
				if phase != HarnessModelStart {
					now := time.Now().UTC()
					events = []SessionEvent{{
						UUID: uuid.NewString(), ExternalID: "sevt_" + uuid.NewString(), EventType: "span.model_request_end",
						Payload: json.RawMessage(`{"type":"span.model_request_end"}`), CreatedAt: now, ProcessedAt: now,
					}}
				}
				if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, phase, events, completion); err != nil {
					t.Fatal(err)
				}
			}
			record(initial, HarnessModelStart, nil)
			record(initial, HarnessModelEnd, &HarnessModelCompletion{
				Message: historyAssistant("Reply"), UserText: "Hi", Compact: true, PreCompactionTokens: 160_000,
			})
			primary := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
			record(primary, HarnessModelStart, nil)
			retry := HarnessLLMRetryState{
				TurnUUID: ref.UUID, TaskUUID: primary.Task.UUID, StepNumber: primary.StepNumber,
				Provider: "test", PolicyKey: "compaction_summary_fallback", RetryID: primary.Task.UUID, Retry: 1,
			}
			record(primary, HarnessModelDeferRetry, &HarnessModelCompletion{DeferredRetry: &retry})
			fallback := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
			if fallback.Lease.Epoch <= primary.Lease.Epoch || fallback.LLMRetry == nil || *fallback.LLMRetry != retry {
				t.Fatalf("fallback epoch=%d retry=%+v", fallback.Lease.Epoch, fallback.LLMRetry)
			}
			record(fallback, HarnessModelStart, nil)
			completion := &HarnessModelCompletion{ErrorType: "model_request_failed_error"}
			if tc.phase == HarnessModelEnd {
				completion = &HarnessModelCompletion{CompactedThroughSeq: fallback.Watermark.TailSeq, CompactionSummary: "Reply delivered"}
			}
			record(fallback, tc.phase, completion)
			if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != tc.state {
				t.Fatalf("fallback turn state = %q, %v", state, err)
			}
			history, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
			if err != nil || (cutoff != nil) != (tc.phase == HarnessModelEnd) || (cutoff == nil && len(history) != 2) {
				t.Fatalf("history length=%d cutoff=%v err=%v", len(history), cutoff, err)
			}
		})
	}
}

func TestHarnessCompactionAfterFinalTextPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_reply_1", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"Final reply"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	events, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		Message:             historyAssistant("Final reply"),
		UserText:            "Original question",
		Compact:             true,
		PreCompactionTokens: 165_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(events, func(e SessionEvent) bool { return e.EventType == "session.status_idle" }) {
		t.Fatalf("turn became idle before compaction finished: %+v", events)
	}

	compactionClaim := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
	if kind, err := store.HarnessTurnTaskKind(ctx, compactionClaim.Lease); err != nil || kind != HarnessCompactionTask {
		t.Fatalf("HarnessTurnTaskKind = %q, %v", kind, err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	endSpan := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_cmp_end", EventType: "span.model_request_end",
		Payload: json.RawMessage(`{"type":"span.model_request_end"}`), CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelEnd, []SessionEvent{endSpan}, &HarnessModelCompletion{CompactionSummary: "stale", CompactedThroughSeq: compactionClaim.Watermark.TailSeq - 1}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("stale checkpoint: %v", err)
	}
	compactedEvents, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelEnd, []SessionEvent{endSpan}, &HarnessModelCompletion{
		CompactedThroughSeq: compactionClaim.Watermark.TailSeq,
		CompactionSummary:   "## Current State\nAnswered original question.",
	})
	if err != nil {
		t.Fatal(err)
	}
	var compactedFound, idleFound bool
	for _, event := range compactedEvents {
		if event.EventType == "agent.thread_context_compacted" {
			compactedFound = true
			var payload struct {
				PreCompactionTokens int64 `json:"pre_compaction_tokens"`
			}
			if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.PreCompactionTokens != 165_000 {
				t.Fatalf("compacted event payload = %s, err = %v", event.Payload, err)
			}
			if strings.Contains(string(event.Payload), "Answered original question") {
				t.Fatalf("compacted event leaked summary text: %s", event.Payload)
			}
		}
		if event.EventType == "session.status_idle" {
			idleFound = true
		}
	}
	if !compactedFound || !idleFound {
		t.Fatalf("missing compacted/idle events: compacted=%t idle=%t events=%+v", compactedFound, idleFound, compactedEvents)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != "completed" {
		t.Fatalf("final turn state = %q, %v", state, err)
	}
	history, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || cutoff == nil || *cutoff != 2 || len(history) != 1 {
		t.Fatalf("post-compaction history = %#v cutoff=%v err=%v", history, cutoff, err)
	}
	user, ok := history[0].(harness.UserMessage)
	if !ok || !strings.Contains(user.Text, "Answered original question.") {
		t.Fatalf("expected UserMessage summary, got %#v", history[0])
	}
}

func TestHarnessCompactionAfterToolBatchAndContinuePostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	call := harness.ToolCall{ID: "toolu_1", Name: "Bash", Arguments: `{"command":"echo hi"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(call)}),

		Pending:             harness.ToolWork{Calls: []harness.ToolCall{call}},
		UserText:            "Run echo hi and explain",
		Compact:             true,
		PreCompactionTokens: 170_000,
	}); err != nil {
		t.Fatal(err)
	}

	toolClaim := claimNextHarnessTask(t, store, ref, HarnessToolTask)
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, toolClaim.Lease, toolClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "hi\n"}, nil); err != nil {
		t.Fatal(err)
	}

	compactionClaim := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
	preHistory, _, err := store.HarnessConversation(compactionClaim.Lease).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || len(preHistory) != 3 {
		t.Fatalf("expected closed tool result before compaction, got %#v (%v)", preHistory, err)
	}
	if _, ok := preHistory[2].(harness.ToolResult); !ok {
		t.Fatalf("last message before compaction = %#v, want ToolResult", preHistory[2])
	}
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, compactionClaim.Lease, compactionClaim.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		CompactedThroughSeq: compactionClaim.Watermark.TailSeq,
		CompactionSummary:   "## Current State\nRan echo hi and got hi.",
	}); err != nil {
		t.Fatal(err)
	}

	continueClaim := claimNextHarnessTask(t, store, ref, HarnessCompactionContinueTask)
	originalPrompt, err := store.HarnessOriginalUserPrompt(ctx, continueClaim.Lease)
	if err != nil || originalPrompt != "Run echo hi and explain" {
		t.Fatalf("HarnessOriginalUserPrompt = %q, %v", originalPrompt, err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, continueClaim.Lease, continueClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	finalMsg := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_after_cmp", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"Output was hi."}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, continueClaim.Lease, continueClaim.CodeSession, HarnessModelEnd, []SessionEvent{finalMsg}, &HarnessModelCompletion{
		Message: historyAssistant("Output was hi."),
	}); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != "completed" {
		t.Fatalf("turn state after continuation = %q, %v", state, err)
	}
	postHistory, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || cutoff == nil || *cutoff != 4 || len(postHistory) != 3 {
		t.Fatalf("post-continuation history = %#v cutoff=%v err=%v", postHistory, cutoff, err)
	}
	contUser, ok := postHistory[1].(harness.UserMessage)
	if !ok || !strings.Contains(contUser.Text, "Run echo hi and explain") {
		t.Fatalf("missing continuation prompt in history: %#v", postHistory[1])
	}
}

func TestHarnessSubagentCompactionPreservesReportPostgres(t *testing.T) {
	ctx, database, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{
		CallID: "toolu_delegate", Name: "subagent", Arguments: json.RawMessage(`{"description":"Worker","prompt":"Inspect repo"}`),
	})
	toolClaim := claimNextHarnessTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Worker"}`), Prompt: "Inspect repo",
	}); err != nil {
		t.Fatal(err)
	}
	child := claimDispatchedChildTurn(t, store, tool.UUID)
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		Message:             historyAssistant("Exact child findings."),
		Compact:             true,
		PreCompactionTokens: 110_000,
	}); err != nil {
		t.Fatal(err)
	}
	var hasCompactionReportKey, hasReportFlag bool
	if err := database.QueryRowContext(ctx, `
		SELECT COALESCE(compaction_state ? 'compaction_report', false),
		       COALESCE((compaction_state->>'has_compaction_report')::boolean, false)
		FROM harness_thread_state
		WHERE session_uuid = $1 AND thread_uuid = $2`,
		child.Lease.Ref.SessionUUID, child.Lease.Ref.EffectiveThreadUUID()).Scan(&hasCompactionReportKey, &hasReportFlag); err != nil {
		t.Fatal(err)
	}
	if hasCompactionReportKey || !hasReportFlag {
		t.Fatalf("unexpected compaction_state before compaction: hasKey=%v hasFlag=%v", hasCompactionReportKey, hasReportFlag)
	}

	childCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
	if childCompact.Subagent == nil || childCompact.Subagent.UUID != child.Subagent.UUID {
		t.Fatalf("subagent compaction lost child thread: %+v", childCompact.Subagent)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	events, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		CompactedThroughSeq: childCompact.Watermark.TailSeq,
		CompactionSummary:   "## Current State\nChild summarized.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(e SessionEvent) bool {
		return e.EventType == "agent.thread_context_compacted" && e.ThreadExternalID != nil && *e.ThreadExternalID == child.Subagent.ExternalID
	}) {
		t.Fatalf("missing child thread compacted event: %+v", events)
	}
	row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
	if err != nil || !found || row.Result == nil || !strings.Contains(*row.Result, "Exact child findings.") || strings.Contains(*row.Result, "Child summarized.") {
		t.Fatalf("parent received wrong child report: %+v, %v", row, err)
	}
	parentResume := claimReadyWake(t, store, ref, HarnessSubagentResult, HarnessModelTask)
	if parentResume.Subagent != nil {
		t.Fatalf("parent did not resume after child compaction: %+v", parentResume.Subagent)
	}
	childHistory, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(child.Subagent.UUID))
	if err != nil || cutoff == nil || *cutoff != 2 || len(childHistory) != 1 {
		t.Fatalf("child history after compaction = %#v cutoff=%v err=%v", childHistory, cutoff, err)
	}
	if err := database.QueryRowContext(ctx, `
		SELECT COALESCE(compaction_state ? 'compaction_report', false),
		       COALESCE(compaction_state ? 'has_compaction_report', false)
		FROM harness_thread_state
		WHERE session_uuid = $1 AND thread_uuid = $2`,
		child.Lease.Ref.SessionUUID, child.Lease.Ref.EffectiveThreadUUID()).Scan(&hasCompactionReportKey, &hasReportFlag); err != nil {
		t.Fatal(err)
	}
	if hasCompactionReportKey || hasReportFlag {
		t.Fatalf("expected report keys cleared after completion: hasKey=%v hasFlag=%v", hasCompactionReportKey, hasReportFlag)
	}
}

func startSubagentForCompactionTest(t *testing.T) (context.Context, *sql.DB, *DB, HarnessTurnRef, HarnessTool, HarnessTurnClaim) {
	t.Helper()
	ctx, database, store, parent := newHarnessControlTurn(t)
	ref := parent.Lease.Ref
	completeHarnessControlModel(t, store, parent, HarnessTool{
		CallID: "toolu_delegate", Name: "subagent", Arguments: json.RawMessage(`{"description":"Worker","prompt":"Inspect repo"}`),
	})
	toolClaim := claimNextHarnessTask(t, store, ref, HarnessToolTask)
	tool, err := store.ActiveHarnessTool(ctx, ref, toolClaim.Task.UUID, toolClaim.Lease.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartHarnessSubagent(ctx, toolClaim.Lease, toolClaim.CodeSession, tool, HarnessDelegation{
		AgentSnapshot: json.RawMessage(`{"type":"inline","name":"Worker"}`), Prompt: "Inspect repo",
	}); err != nil {
		t.Fatal(err)
	}
	child := claimDispatchedChildTurn(t, store, tool.UUID)
	if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	return ctx, database, store, ref, tool, child
}

func TestHarnessSubagentCompactionReportEdgeCasesPostgres(t *testing.T) {
	t.Run("emptyOutput", func(t *testing.T) {
		ctx, _, store, ref, tool, child := startSubagentForCompactionTest(t)
		if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			Message:             harness.AssistantMessage{},
			Compact:             true,
			PreCompactionTokens: 110_000,
		}); err != nil {
			t.Fatal(err)
		}
		childCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			CompactedThroughSeq: childCompact.Watermark.TailSeq,
			CompactionSummary:   "## Current State\nEmpty child output.",
		}); err != nil {
			t.Fatal(err)
		}
		row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
		if err != nil || !found || row.Result == nil || strings.Contains(*row.Result, "Inspect repo") || strings.Contains(*row.Result, "Empty child output.") {
			t.Fatalf("unexpected parent tool result for empty output: %+v err=%v", row, err)
		}
	})

	t.Run("thinkingOnly", func(t *testing.T) {
		ctx, _, store, ref, tool, child := startSubagentForCompactionTest(t)
		if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			Message:             harness.AssistantMessage{Blocks: []harness.AssistantBlock{{Reasoning: &harness.ReasoningBlock{Text: "internal thoughts"}}}},
			Compact:             true,
			PreCompactionTokens: 110_000,
		}); err != nil {
			t.Fatal(err)
		}
		childCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			CompactedThroughSeq: childCompact.Watermark.TailSeq,
			CompactionSummary:   "## Current State\nThinking only.",
		}); err != nil {
			t.Fatal(err)
		}
		row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
		if err != nil || !found || row.Result == nil || strings.Contains(*row.Result, "internal thoughts") {
			t.Fatalf("unexpected parent tool result for thinking-only output: %+v err=%v", row, err)
		}
	})

	t.Run("corruptedTailFailsWithoutSilentFallback", func(t *testing.T) {
		ctx, database, store, _, _, child := startSubagentForCompactionTest(t)
		if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			Message:             harness.AssistantMessage{},
			Compact:             true,
			PreCompactionTokens: 110_000,
		}); err != nil {
			t.Fatal(err)
		}
		execClaimTest(t, ctx, database, `UPDATE harness_thread_state SET compaction_state = compaction_state || '{"has_compaction_report":true}'::jsonb WHERE session_uuid = $1 AND thread_uuid = $2`,
			child.Lease.Ref.SessionUUID, child.Lease.Ref.EffectiveThreadUUID())
		childCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, childCompact.Lease, childCompact.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			CompactedThroughSeq: childCompact.Watermark.TailSeq,
			CompactionSummary:   "## Current State\nShould fail.",
		}); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("expected ErrInvalidState on non-assistant tail, got %v", err)
		}
	})

	t.Run("largeReportAndRetryPreservesFlag", func(t *testing.T) {
		ctx, database, store, ref, tool, child := startSubagentForCompactionTest(t)
		largeText := strings.Repeat("A", 80<<10) + "TAIL_MARKER"
		if _, err := store.RecordHarnessModelEvents(ctx, child.Lease, child.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			Message:             historyAssistant(largeText),
			Compact:             true,
			PreCompactionTokens: 110_000,
		}); err != nil {
			t.Fatal(err)
		}
		var stateBytes int
		if err := database.QueryRowContext(ctx, `SELECT octet_length(COALESCE(compaction_state::text, '')) FROM harness_thread_state WHERE session_uuid = $1 AND thread_uuid = $2`,
			child.Lease.Ref.SessionUUID, child.Lease.Ref.EffectiveThreadUUID()).Scan(&stateBytes); err != nil {
			t.Fatal(err)
		}
		if stateBytes > 512 {
			t.Fatalf("compaction_state unexpectedly large: %d bytes", stateBytes)
		}

		firstCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, firstCompact.Lease, firstCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, firstCompact.Lease, firstCompact.CodeSession, HarnessModelError, nil, nil); err != nil {
			t.Fatal(err)
		}

		retryCompact := claimNextHarnessTask(t, store, child.Lease.Ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, retryCompact.Lease, retryCompact.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, retryCompact.Lease, retryCompact.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
			CompactedThroughSeq: retryCompact.Watermark.TailSeq,
			CompactionSummary:   "## Current State\nLarge report compacted.",
		}); err != nil {
			t.Fatal(err)
		}
		row, found, err := NewCloudHarnessMapper(store.mapperDB).FindTool(ctx, ref, tool.UUID)
		if err != nil || !found || row.Result == nil || !strings.Contains(*row.Result, "AAAA") {
			t.Fatalf("parent missing large report after compaction retry: found=%v err=%v", found, err)
		}
		if len(*row.Result) > 70<<10 {
			t.Fatalf("expected parent tool result bounded near 64 KiB, got %d bytes", len(*row.Result))
		}
	})
}

func TestHarnessCompactionRetriesExhaustedFailsTurnPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_reply_fail", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"Reply"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		Message: historyAssistant("Reply"), UserText: "Hi", Compact: true, PreCompactionTokens: 160_000,
	}); err != nil {
		t.Fatal(err)
	}
	var lastEvents []SessionEvent
	for range HarnessModelAttempts {
		cmp := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
		if _, err := store.RecordHarnessModelEvents(ctx, cmp.Lease, cmp.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		var err error
		lastEvents, err = store.RecordHarnessModelEvents(ctx, cmp.Lease, cmp.CodeSession, HarnessModelError, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != "failed" {
		t.Fatalf("exhausted compaction turn state = %q, %v", state, err)
	}
	if slices.ContainsFunc(lastEvents, func(e SessionEvent) bool { return e.EventType == "agent.thread_context_compacted" }) {
		t.Fatalf("failed compaction emitted compacted event: %+v", lastEvents)
	}
	history, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || cutoff != nil || len(history) != 2 {
		t.Fatalf("failed compaction corrupted history = %#v cutoff=%v err=%v", history, cutoff, err)
	}
}

func TestHarnessCompactionInterruptDoesNotPersistSummaryPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	reply := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_reply_int", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"Reply"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{
		Message: historyAssistant("Reply"), UserText: "Hi", Compact: true, PreCompactionTokens: 160_000,
	}); err != nil {
		t.Fatal(err)
	}
	cmp := claimNextHarnessTask(t, store, ref, HarnessCompactionTask)
	if _, err := store.RecordHarnessModelEvents(ctx, cmp.Lease, cmp.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	interrupt := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_interrupt_cmp", EventType: "user.interrupt",
		Payload: json.RawMessage(`{"type":"user.interrupt"}`), CreatedAt: now.Add(time.Second), ProcessedAt: now.Add(time.Second),
	}
	if _, err := store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != HarnessInterrupted {
		t.Fatalf("interrupted compaction state = %q, %v", state, err)
	}
	history, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || cutoff != nil || len(history) != 2 {
		t.Fatalf("interrupted compaction altered history = %#v cutoff=%v err=%v", history, cutoff, err)
	}
}

func TestHarnessTurnStoppingContinuationPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	now := time.Now().UTC()
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	draft := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_draft_cont", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"draft"}]}`),
		CreatedAt: now, ProcessedAt: now,
	}
	firstEvents, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, []SessionEvent{draft}, &HarnessModelCompletion{
		Message:  historyAssistant("draft"),
		UserText: "Build report",
		ContinueMessages: []harness.MessageWithID{{
			ID:      "goal:1",
			Message: harness.NewUserMessage("check deliverables", nil),
		}},
		HitMaxTokens: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(firstEvents, func(e SessionEvent) bool { return e.EventType == "session.status_idle" }) {
		t.Fatalf("continuation step emitted premature session.status_idle: %+v", firstEvents)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != "pending" {
		t.Fatalf("turn state after continuation = %q, %v; want pending", state, err)
	}

	contClaim := claimNextHarnessTask(t, store, ref, HarnessTurnContinueTask)
	if contClaim.StepNumber != 2 || contClaim.TurnContinuations != 1 || !contClaim.HitMaxTokens {
		t.Fatalf("continuation claim = step:%d cont:%d hitMax:%t, want 2/1/true", contClaim.StepNumber, contClaim.TurnContinuations, contClaim.HitMaxTokens)
	}
	if len(contClaim.ContinueMessages) != 1 || contClaim.ContinueMessages[0].ID != "goal:1" || contClaim.ContinueMessages[0].Text != "check deliverables" {
		t.Fatalf("continuation messages = %+v, want [goal:1]", contClaim.ContinueMessages)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, contClaim.Lease, contClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	finalMsg := SessionEvent{
		UUID: uuid.NewString(), ExternalID: "sevt_final_cont", EventType: "agent.message",
		Payload:   json.RawMessage(`{"type":"agent.message","content":[{"type":"text","text":"final report"}]}`),
		CreatedAt: now.Add(time.Second), ProcessedAt: now.Add(time.Second),
	}
	finalEvents, err := store.RecordHarnessModelEvents(ctx, contClaim.Lease, contClaim.CodeSession, HarnessModelEnd, []SessionEvent{finalMsg}, &HarnessModelCompletion{
		Message: historyAssistant("final report"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(finalEvents, func(e SessionEvent) bool { return e.EventType == "session.status_idle" }) {
		t.Fatalf("final step missing session.status_idle: %+v", finalEvents)
	}
	if state, err := store.HarnessTurnState(ctx, ref); err != nil || state != "completed" {
		t.Fatalf("final turn state = %q, %v; want completed", state, err)
	}
	history, cutoff, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || cutoff != nil || len(history) != 4 {
		t.Fatalf("post-continuation history = %#v cutoff=%v err=%v", history, cutoff, err)
	}
	contUser, ok := history[2].(harness.UserMessage)
	if !ok || contUser.Text != "check deliverables" {
		t.Fatalf("history[2] = %#v, want continuation user message", history[2])
	}
	finalAssistant, ok := history[3].(harness.AssistantMessage)
	if !ok || finalAssistant.TextContent("\n") != "final report" {
		t.Fatalf("history[3] = %#v, want final report", history[3])
	}
}

func TestHarnessStepSummaryAtomicPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	lease := claim.Lease
	thread := harness.ThreadID(lease.Ref.SessionUUID)
	conv := store.HarnessConversation(lease)
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{{ID: "u1", Message: harness.NewUserMessage("question", nil)}, {ID: "a1", Message: historyAssistant("answer")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	event := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_step_compact", EventType: "agent.thread_context_compacted", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"id":"sevt_step_compact","type":"agent.thread_context_compacted","pre_compaction_tokens":2048}`)}
	save := func(l HarnessTurnLease, seq int64) error {
		_, err := store.RecordHarnessModelEvents(ctx, l, claim.CodeSession, HarnessModelThinking, []SessionEvent{event}, &HarnessModelCompletion{StepSummary: &HarnessStepSummary{ThreadID: thread, Summary: "checkpoint", UpToSeq: seq}})
		return err
	}
	checkEmpty := func() {
		t.Helper()
		if _, err := store.GetSessionEvent(ctx, lease.Ref.WorkspaceUUID, harnessControlSessionID, event.ExternalID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unexpected event after failure: %v", err)
		}
		if s, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, nil); err != nil || s != nil {
			t.Fatalf("unexpected summary after failure: %+v %v", s, err)
		}
	}
	stale := lease
	stale.Epoch++
	if err := save(stale, 2); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("stale lease: %v", err)
	}
	checkEmpty()
	if err := save(lease, 3); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("invalid prefix: %v", err)
	}
	checkEmpty()
	if err := save(lease, 2); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetSessionEvent(ctx, lease.Ref.WorkspaceUUID, harnessControlSessionID, event.ExternalID); err != nil || got.EventType != event.EventType || strings.Contains(string(got.Payload), "checkpoint") {
		t.Fatalf("event: %+v %v", got, err)
	}
	if s, err := conv.LoadLatestCompactionSummaryUpTo(ctx, thread, nil); err != nil || s == nil || s.Summary != "checkpoint" || s.UpToOrder != 2 {
		t.Fatalf("summary: %+v %v", s, err)
	}
}

func TestHarnessStepSummaryIdempotentReplayPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	lease := claim.Lease
	thread := harness.ThreadID(lease.Ref.SessionUUID)
	conv := store.HarnessConversation(lease)
	if err := conv.AppendMessages(ctx, thread, []harness.MessageWithID{
		{ID: "u1", Message: harness.NewUserMessage("question", nil)},
		{ID: "a1", Message: historyAssistant("answer")},
		{ID: "result", Message: harness.ToolResult{CallID: "c1", Text: strings.Repeat("follow-up", 20)}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	prunes := []harness.ToolPruneTarget{{EntrySeq: 3, MessageID: "result", Marker: harness.DefaultToolPruneMarker, PrunerVersion: harness.CurrentToolPruneVersion, CallID: "c1", HeadChars: 12, TailChars: 8}}
	summary := &HarnessStepSummary{
		ThreadID:           thread,
		CompactionID:       "cmp_replay_1",
		Summary:            "checkpoint",
		UpToSeq:            2,
		RetainedToolPrunes: prunes,
	}
	compactEvent := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_step_replay",
		EventType:   "agent.thread_context_compacted",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"id":"sevt_step_replay","type":"agent.thread_context_compacted","pre_compaction_tokens":2048}`),
	}
	committed, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{compactEvent}, &HarnessModelCompletion{StepSummary: summary})
	if err != nil || len(committed) != 1 {
		t.Fatalf("initial RecordHarnessModelEvents = (%d, %v), want (1, nil)", len(committed), err)
	}
	stateStore := store.HarnessState(lease)
	anchor := HarnessTokenAnchor{EnvelopeDigest: "digest-1", HasUsage: true, InputTokens: 512, OutputTokens: 64}
	if err := stateStore.SetTokenAnchor(ctx, thread, &anchor); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{compactEvent}, &HarnessModelCompletion{StepSummary: summary})
	if err != nil || len(replayed) != 0 {
		t.Fatalf("idempotent replay RecordHarnessModelEvents = (%d, %v), want (0, nil)", len(replayed), err)
	}
	stepState, err := stateStore.GetStepState(ctx, thread)
	if err != nil || stepState.TokenAnchor == nil || stepState.TokenAnchor.InputTokens != 512 {
		t.Fatalf("replay modified TokenAnchor: %+v, %v", stepState.TokenAnchor, err)
	}
	mutatedPrune := *summary
	mutatedPrune.RetainedToolPrunes = []harness.ToolPruneTarget{{EntrySeq: 3, MessageID: "result", Marker: harness.DefaultToolPruneMarker, PrunerVersion: harness.CurrentToolPruneVersion, CallID: "c1", HeadChars: 4, TailChars: 4}}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{compactEvent}, &HarnessModelCompletion{StepSummary: &mutatedPrune}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("mutated retainedToolPrunes replay = %v, want ErrInvalidState", err)
	}
	orphanEvent := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_step_orphan_event",
		EventType:   "agent.thread_context_compacted",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"id":"sevt_step_orphan_event","type":"agent.thread_context_compacted"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{orphanEvent}, &HarnessModelCompletion{StepSummary: summary}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("missing public event with existing checkpoint = %v, want ErrInvalidState", err)
	}
	splitEventOnly := SessionEvent{
		UUID:        uuid.NewString(),
		ExternalID:  "sevt_split_event_only",
		EventType:   "agent.thread_context_compacted",
		CreatedAt:   now,
		ProcessedAt: now,
		Payload:     json.RawMessage(`{"id":"sevt_split_event_only","type":"agent.thread_context_compacted"}`),
	}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{splitEventOnly}, nil); err != nil {
		t.Fatal(err)
	}
	missingCP := HarnessStepSummary{ThreadID: thread, CompactionID: "cmp_missing", Summary: "checkpoint", UpToSeq: 2}
	if _, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, HarnessModelThinking, []SessionEvent{splitEventOnly}, &HarnessModelCompletion{StepSummary: &missingCP}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("public event without checkpoint = %v, want ErrInvalidState", err)
	}
}
