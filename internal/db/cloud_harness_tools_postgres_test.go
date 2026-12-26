//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessToolTaskCheckpointPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 1, sessioncontract.CloudHarnessRuntime, "running")
	sessionID := "sesn_claim_1"
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime = $1 WHERE uuid = $2`, sessioncontract.CloudHarnessRuntime, sessionUUID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'active' WHERE external_id = $1`, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
		VALUES ('sthr_harness', $1, $2, $3, $4, '{}', 'running')`, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionID)
	ref := appendHarnessTestInput(t, store, sessionUUID, sessionID, "sevt_harness_input")
	until := time.Now().Add(time.Minute)

	initial, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "initial-hash", until)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActiveHarnessTool(ctx, ref, "", initial.Lease.Epoch); !errors.Is(err, ErrNotFound) {
		t.Fatalf("model task had tool authority: %v", err)
	}
	thread := harness.ThreadID(ref.SessionUUID)
	user := harness.NewUserMessage("read", nil)
	if present, err := store.HarnessConversation(initial.Lease).HasMessageID(ctx, thread, ref.UUID); err != nil || present {
		t.Fatalf("user input was appended before the model returned: %t, %v", present, err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	spec := HarnessTool{CallID: "toolu_read", Name: "Read", Arguments: json.RawMessage(`{"file_path":"/tmp/example"}`)}
	requestedCall := spec.conversationCall()
	completion := &HarnessModelCompletion{Message: historyBlocks([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(requestedCall)}), Pending: harness.ToolWork{Calls: []harness.ToolCall{requestedCall}}, UserText: user.Text}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, completion); err != nil {
		t.Fatal(err)
	}

	superseded := func(delivery HarnessTurnDelivery) HarnessTurnClaim {
		t.Helper()
		current, _, err := store.HarnessTurnTask(ctx, ref)
		if err != nil || current.InputUUID == "" || current.InputUUID == delivery.InputUUID {
			t.Fatalf("missing new resume input: %+v, %v", current, err)
		}
		if _, err = store.ClaimHarnessTurn(ctx, ref, delivery, "old-input", until); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("old input accepted: %v", err)
		}
		delivery.InputUUID = current.InputUUID
		stale, err := store.ClaimHarnessTurn(ctx, ref, delivery, "stale-task", until)
		if err != nil || !stale.Superseded || stale.Task != current {
			t.Fatalf("missing current task: %+v %v", stale, err)
		}
		return stale
	}
	stale := superseded(HarnessTurnDelivery{})
	if stale.Task.Kind != HarnessToolTask {
		t.Fatal(stale.Task)
	}
	nextRef := appendHarnessTestInput(t, store, sessionUUID, sessionID, "sevt_harness_next")
	if _, err := store.ClaimHarnessTurn(ctx, nextRef, HarnessTurnDelivery{}, "out-of-order-hash", until); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("later input displaced the outstanding execution: %v", err)
	}
	toolDelivery := HarnessTurnDelivery{InputUUID: stale.Task.InputUUID, TaskUUID: stale.Task.UUID, ToolUUID: stale.Task.ToolUUID, Kind: HarnessToolTask}
	for _, mismatched := range []HarnessTurnDelivery{
		{InputUUID: toolDelivery.InputUUID, TaskUUID: toolDelivery.TaskUUID, ToolUUID: toolDelivery.ToolUUID, Kind: HarnessModelTask},
		{InputUUID: toolDelivery.InputUUID, TaskUUID: toolDelivery.TaskUUID, ToolUUID: uuid.NewString(), Kind: HarnessToolTask},
	} {
		if _, err := store.ClaimHarnessTurn(ctx, ref, mismatched, "invalid-hash", until); !errors.Is(err, ErrInvalidState) {
			t.Fatalf("claimed task with mismatched delivery metadata: %v", err)
		}
	}
	call, err := store.ClaimHarnessTurn(ctx, ref, toolDelivery, "tool-hash", until)
	if err != nil {
		t.Fatalf("claim tool delivery = %+v, %v", call.Task, err)
	}
	if _, err := store.ActiveHarnessTool(ctx, ref, call.Task.UUID, initial.Lease.Epoch); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old owner received tool authority: %v", err)
	}
	tool, err := store.ActiveHarnessTool(ctx, ref, call.Task.UUID, call.Lease.Epoch)
	if err != nil || tool.CallID != spec.CallID || tool.Name != spec.Name || !json.Valid(tool.Arguments) || tool.Result != nil {
		t.Fatalf("tool : %+v, %v", tool, err)
	}
	result := sessioncontract.HarnessToolResult{Text: "file contents"}
	if _, err := store.FinishHarnessTool(ctx, sessionID, initial.Lease, tool.UUID, result, nil); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("old owner recorded a tool result: %v", err)
	}
	if _, err := store.FinishHarnessTool(ctx, sessionID, call.Lease, tool.UUID, result, nil); err != nil {
		t.Fatal(err)
	}

	staleTool := superseded(toolDelivery)
	if staleTool.Task.Kind != HarnessModelTask {
		t.Fatal(staleTool.Task)
	}
	modelDelivery := HarnessTurnDelivery{InputUUID: staleTool.Task.InputUUID, TaskUUID: staleTool.Task.UUID, ToolUUID: tool.UUID, Kind: HarnessModelTask}
	continuation, err := store.ClaimHarnessTurn(ctx, ref, modelDelivery, "next-model-hash", until)
	if err != nil {
		t.Fatalf("claim model delivery = %+v, %v", continuation.Task, err)
	}
	tools, err := store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 1 || tools[0].Result == nil || *tools[0].Result != result.Text {
		t.Fatalf("durable tool results = %+v, %v", tools, err)
	}
	toolInput := harness.ToolResult{CallID: harness.ToolCallID(spec.CallID), Text: result.Text}
	conversation := store.HarnessConversation(continuation.Lease)
	if found, err := conversation.HasMessageID(ctx, thread, tool.UUID+":result"); err != nil || found {
		t.Fatalf("tool result was appended before the model returned: %t, %v", found, err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, continuation.Lease, continuation.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reply := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_harness_reply", EventType: "agent.message", CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`)}
	if _, err := store.RecordHarnessModelEvents(ctx, continuation.Lease, continuation.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{Message: historyAssistant("done")}); err != nil {
		t.Fatal(err)
	}
	next, err := store.ClaimHarnessTurn(ctx, nextRef, HarnessTurnDelivery{}, "next-turn-hash", until)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "replayed-old-input", until); !errors.Is(err, ErrNotFound) {
		t.Fatalf("settled input displaced the next execution: %v", err)
	}
	history, err := store.HarnessConversation(next.Lease).LoadHistoryUpTo(ctx, thread, nil, nil)
	want := []harness.Message{
		user, historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(spec.conversationCall())}),

		toolInput, historyAssistant("done"),
	}
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("recovered history = %+v, %v", history, err)
	}

	verifyHarnessFailedTurn(t, store, next, thread, want)
}

func TestHarnessRetryAfterToolRetainsCurrentTurnPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	thread := harness.ThreadID(ref.SessionUUID)
	tool := HarnessTool{CallID: "toolu_read", Name: "Read", Arguments: json.RawMessage(`{}`)}
	completeHarnessControlModel(t, store, initial, tool)
	claimedTool := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	result := sessioncontract.HarnessToolResult{Text: "output"}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, claimedTool.Lease, claimedTool.Task.ToolUUID, result, nil); err != nil {
		t.Fatal(err)
	}
	model := claimHarnessSubagentTask(t, store, ref, HarnessModelTask)
	output := harness.ToolResult{CallID: harness.ToolCallID(tool.CallID), Text: result.Text}
	verifyHarnessFailedTurn(t, store, model, thread, []harness.Message{
		harness.NewUserMessage("Start", nil), historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(tool.conversationCall())}),

		output,
	})
}

func TestHarnessMultiToolBatchCheckpointPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	thread := harness.ThreadID(ref.SessionUUID)
	firstCall := harness.ToolCall{ID: "toolu_a", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`}
	secondCall := harness.ToolCall{ID: "toolu_b", Name: "Read", Arguments: `{"file_path":"/tmp/b"}`}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	completion := &HarnessModelCompletion{
		UserText: "Read both",
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			TextAssistantBlock("Reading."), harness.ToolCallAssistantBlock(firstCall), harness.
			ToolCallAssistantBlock(secondCall)}),

		Pending: harness.ToolWork{Calls: []harness.ToolCall{firstCall, secondCall}},
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, completion); err != nil {
		t.Fatal(err)
	}
	firstClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	firstTool, err := store.ActiveHarnessTool(ctx, ref, firstClaim.Task.UUID, firstClaim.Lease.Epoch)
	if err != nil || firstTool.CallID != string(firstCall.ID) {
		t.Fatalf("first active tool = %+v, %v", firstTool, err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, firstClaim.Lease, firstTool.UUID, sessioncontract.HarnessToolResult{Text: "alpha"}, nil); err != nil {
		t.Fatal(err)
	}
	secondClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	secondTool, err := store.ActiveHarnessTool(ctx, ref, secondClaim.Task.UUID, secondClaim.Lease.Epoch)
	if err != nil || secondTool.CallID != string(secondCall.ID) {
		t.Fatalf("second active tool = %+v, %v", secondTool, err)
	}
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, secondClaim.Lease, secondTool.UUID, sessioncontract.HarnessToolResult{Text: "beta", Failed: true}, nil); err != nil {
		t.Fatal(err)
	}
	modelClaim := claimHarnessSubagentTask(t, store, ref, HarnessModelTask)
	if count, err := store.HarnessExecutionToolCount(ctx, modelClaim.Lease); err != nil || count != 2 {
		t.Fatalf("execution tool count = %d, %v", count, err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, modelClaim.Lease, modelClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	reply := SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_multi_done", EventType: "agent.message", CreatedAt: now, ProcessedAt: now,
		Payload: json.RawMessage(`{"content":[{"type":"text","text":"both done"}]}`)}
	if _, err := store.RecordHarnessModelEvents(ctx, modelClaim.Lease, modelClaim.CodeSession, HarnessModelEnd, []SessionEvent{reply}, &HarnessModelCompletion{Message: historyAssistant("both done")}); err != nil {
		t.Fatal(err)
	}
	history, err := store.HarnessConversation(HarnessTurnLease{Ref: ref}).LoadHistoryUpTo(ctx, thread, nil, nil)
	want := []harness.Message{
		harness.NewUserMessage("Read both", nil), historyBlocks([]harness.
			AssistantBlock{harness.
			TextAssistantBlock("Reading."), harness.ToolCallAssistantBlock(firstCall), harness.
			ToolCallAssistantBlock(secondCall)}),

		harness.ToolResult{CallID: firstCall.ID, Text: "alpha"},
		harness.ToolResult{CallID: secondCall.ID, Text: "beta", Failed: true}, historyAssistant("both done"),
	}
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("multi-tool history = %+v, %v", history, err)
	}
	conversation := store.HarnessConversation(HarnessTurnLease{Ref: ref})
	entries, err := conversation.LoadSequencedEntriesRange(ctx, thread, nil, nil)
	if err != nil || len(entries) != 7 {
		t.Fatalf("multi-tool entries = %d, err = %v", len(entries), err)
	}
	wantKinds := []harness.EntryKind{"user/message", "assistant/message", harness.EntryKindToolCall, harness.EntryKindToolCall, "tool/result", "tool/result", "assistant/message"}
	for i, kind := range wantKinds {
		if got := persistence.StorageKind(entries[i].Entry); got != kind {
			t.Fatalf("entry[%d] kind = %q, want %q", i, got, kind)
		}
	}
	if entries[2].Entry.ToolCall == nil || entries[2].Entry.ToolCall.CallID != firstCall.ID || entries[2].Entry.ToolCall.Name != firstCall.Name || entries[2].Entry.ToolCall.Arguments != firstCall.Arguments {
		t.Fatalf("first tool/call = %+v", entries[2].Entry.ToolCall)
	}
	if entries[3].Entry.ToolCall == nil || entries[3].Entry.ToolCall.CallID != secondCall.ID || entries[3].Entry.ToolCall.Name != secondCall.Name || entries[3].Entry.ToolCall.Arguments != secondCall.Arguments {
		t.Fatalf("second tool/call = %+v", entries[3].Entry.ToolCall)
	}
	if !slices.Equal(entries[4].Entry.Facts.SourceEventSeqs, []int64{entries[2].Seq}) {
		t.Fatalf("first tool/result sourceEventSeqs = %v, want [%d]", entries[4].Entry.Facts.SourceEventSeqs, entries[2].Seq)
	}
	if !slices.Equal(entries[5].Entry.Facts.SourceEventSeqs, []int64{entries[3].Seq}) {
		t.Fatalf("second tool/result sourceEventSeqs = %v, want [%d]", entries[5].Entry.Facts.SourceEventSeqs, entries[3].Seq)
	}
	if err := conversation.RecordToolPrunes(ctx, thread, []harness.ToolPruneTarget{{
		EntrySeq:      entries[4].Seq,
		MessageID:     entries[4].ID,
		CallID:        string(firstCall.ID),
		HeadChars:     1,
		TailChars:     1,
		Marker:        ".",
		PrunerVersion: harness.CurrentToolPruneVersion,
	}}); err != nil {
		t.Fatalf("prune tool/result with sourceEventSeqs: %v", err)
	}
	wm, err := conversation.LoadWatermark(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	surface, err := conversation.LoadHistorySurface(ctx, thread, wm)
	if err != nil || surface.Messages[2].(harness.ToolResult).Text != "a.a" {
		t.Fatalf("surface after prune = (%+v, %v)", surface.Messages, err)
	}
}

func TestHarnessMultiToolBatchAllowsLargeToolCountsPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	firstBatch := make([]harness.ToolCall, 0, 15)
	for index := range 15 {
		firstBatch = append(firstBatch, harness.ToolCall{
			ID:        harness.ToolCallID(fmt.Sprintf("toolu_init_%d", index)),
			Name:      "Read",
			Arguments: `{"file_path":"/tmp/a"}`,
		})
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		UserText: "Run batch",
		Message:  toolCallAssistantMessage(firstBatch...),
		Pending:  harness.ToolWork{Calls: firstBatch},
	}); err != nil {
		t.Fatal(err)
	}
	for range firstBatch {
		toolClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
		if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, toolClaim.Lease, toolClaim.Task.ToolUUID, sessioncontract.HarnessToolResult{Text: "ok"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	modelClaim := claimHarnessSubagentTask(t, store, ref, HarnessModelTask)
	if _, err := store.RecordHarnessModelEvents(ctx, modelClaim.Lease, modelClaim.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	nextBatch := make([]harness.ToolCall, 0, 4)
	for index := range 4 {
		nextBatch = append(nextBatch, harness.ToolCall{
			ID:        harness.ToolCallID(fmt.Sprintf("toolu_next_%d", index)),
			Name:      "Read",
			Arguments: `{"file_path":"/tmp/b"}`,
		})
	}
	if _, err := store.RecordHarnessModelEvents(ctx, modelClaim.Lease, modelClaim.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		Message: toolCallAssistantMessage(nextBatch...),
		Pending: harness.ToolWork{Calls: nextBatch},
	}); err != nil {
		t.Fatalf("second tool batch failed: %v", err)
	}
	nextClaim := claimHarnessSubagentTask(t, store, ref, HarnessToolTask)
	if count, err := store.HarnessExecutionToolCount(ctx, nextClaim.Lease); err != nil || count != len(firstBatch)+len(nextBatch) {
		t.Fatalf("tool count after second batch = %d, %v", count, err)
	}
}

func verifyHarnessFailedTurn(t *testing.T, store *DB, claim HarnessTurnClaim, thread harness.ThreadID, want []harness.Message) {
	t.Helper()
	ctx := t.Context()
	ref := claim.Lease.Ref
	for attempt := 1; attempt <= HarnessModelAttempts; attempt++ {
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelError, nil, nil); err != nil {
			t.Fatal(err)
		}
		if attempt < HarnessModelAttempts {
			claim = claimHarnessSubagentTask(t, store, ref, claim.Task.Kind)
		}
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "failed" {
		t.Fatalf("retry exhaustion = %q, %v", state, err)
	}
	conversation := store.HarnessConversation(claim.Lease)
	history, err := conversation.LoadHistoryUpTo(ctx, thread, nil, nil)
	if err != nil || !reflect.DeepEqual(history, want) {
		t.Fatalf("failed turn changed prior history: %+v, %v", history, err)
	}
}
func seedHarnessToolInput(t *testing.T, database *sql.DB, sessionUUID, sessionID, eventID string) HarnessTurnRef {
	t.Helper()
	ref := HarnessTurnRef{UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID}
	execClaimTest(t, t.Context(), database, `INSERT INTO session_events (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload)
		VALUES ($1, $2, $3, $4, $5, $6, 'user.message', '{"content":[{"type":"text","text":"read"}]}')`,
		ref.UUID, eventID, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, sessionID)
	return ref
}

func appendHarnessTestInput(t *testing.T, store *DB, sessionUUID, sessionID, eventID string) HarnessTurnRef {
	t.Helper()
	ref := HarnessTurnRef{UUID: uuid.NewString(), OrganizationUUID: claimTestOrganization, WorkspaceUUID: claimTestWorkspace, SessionUUID: sessionUUID, ThreadUUID: sessionUUID}
	if _, err := store.AppendSessionUserEvents(t.Context(), ref.WorkspaceUUID, sessionID, []SessionEvent{{
		UUID: ref.UUID, ExternalID: eventID, EventType: "user.message", CreatedAt: time.Now().UTC(),
		Payload: json.RawMessage(`{"content":[{"type":"text","text":"read"}]}`),
	}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	return ref
}
