//go:build integration

package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessLLMRetryPersistenceAndResetPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref
	until := time.Now().Add(time.Minute)

	if err := store.SaveHarnessLLMRetry(ctx, initial.Lease, HarnessLLMRetryState{
		TurnUUID:   ref.UUID,
		TaskUUID:   initial.Task.UUID,
		StepNumber: initial.StepNumber,
		Provider:   "anthropic",
		PolicyKey:  "policy-a",
		RetryID:    "rid-initial",
		Retry:      1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}

	claim := initial
	for retry := 2; retry <= HarnessModelAttempts+2; retry++ {
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelDeferRetry, nil, &HarnessModelCompletion{
			DeferredRetry: &HarnessLLMRetryState{
				TurnUUID:   ref.UUID,
				TaskUUID:   claim.Task.UUID,
				StepNumber: claim.StepNumber,
				Provider:   "anthropic",
				PolicyKey:  "policy-a",
				RetryID:    "rid-initial",
				Retry:      retry,
			},
		}); err != nil {
			t.Fatalf("defer retry %d: %v", retry, err)
		}
		state, err := store.HarnessTurnState(ctx, ref)
		if err != nil || state != "pending" {
			t.Fatalf("turn state after defer %d = %q, %v; want pending", retry, state, err)
		}
		delivery, err := recoveryTestDelivery(ctx, store, ref)
		if err != nil {
			t.Fatal(err)
		}
		reclaimed, err := store.ClaimHarnessTurn(ctx, ref, delivery, "worker-"+uuid.NewString(), until)
		if err != nil {
			t.Fatalf("reclaim after defer %d: %v", retry, err)
		}
		if reclaimed.Attempts != 1 {
			t.Fatalf("deferred retry consumed recovery budget: %d", reclaimed.Attempts)
		}
		if reclaimed.LLMRetry == nil || reclaimed.LLMRetry.Retry != retry || reclaimed.LLMRetry.RetryID != "rid-initial" {
			t.Fatalf("reclaimed LLMRetry = %+v, want retry=%d retry_id=rid-initial", reclaimed.LLMRetry, retry)
		}
		claim = reclaimed
		if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStart, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	spec := HarnessTool{CallID: "toolu_step1", Name: "Read", Arguments: json.RawMessage(`{"file_path":"/tmp/a"}`)}
	call := spec.conversationCall()
	if _, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelEnd, nil, &HarnessModelCompletion{
		Message: historyBlocks([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(call)}),

		Pending:  harness.ToolWork{Calls: []harness.ToolCall{call}},
		UserText: "hello",
	}); err != nil {
		t.Fatal(err)
	}

	claimNext := func(kind string) HarnessTurnClaim {
		t.Helper()
		delivery, err := recoveryTestDelivery(ctx, store, ref)
		if err != nil {
			t.Fatal(err)
		}
		stale, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{InputUUID: delivery.InputUUID}, "stale", until)
		if err != nil || !stale.Superseded || stale.Task.Kind != kind || stale.Task.UUID != delivery.TaskUUID {
			t.Fatalf("expected superseding %s task, got %q, %v", kind, stale.Task.Kind, err)
		}
		next, err := store.ClaimHarnessTurn(ctx, ref, delivery, "worker-"+uuid.NewString(), until)
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	toolClaim := claimNext(HarnessToolTask)
	if _, err := store.FinishHarnessTool(ctx, harnessControlSessionID, toolClaim.Lease, toolClaim.Task.UUID, sessioncontract.HarnessToolResult{Text: "ok"}, nil); err != nil {
		t.Fatal(err)
	}
	nextModel := claimNext(HarnessModelTask)
	if nextModel.Attempts != 1 {
		t.Fatalf("new step inherited attempts: %d", nextModel.Attempts)
	}
	if nextModel.LLMRetry != nil {
		t.Fatalf("expected llm_retry cleared on step advance, got %+v", nextModel.LLMRetry)
	}
}

func TestHarnessLLMRetryTerminalErrorEmitsExhaustedOrderPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref

	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	events, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelTerminalError, nil, &HarnessModelCompletion{
		ErrorType: "model_rate_limited_error",
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "failed" {
		t.Fatalf("turn state = %q, %v; want failed", state, err)
	}

	types := make([]string, 0, len(events))
	var errPayload map[string]any
	var idlePayload map[string]any
	for _, ev := range events {
		types = append(types, ev.EventType)
		if ev.EventType == "session.error" {
			_ = json.Unmarshal(ev.Payload, &errPayload)
		}
		if ev.EventType == "session.status_idle" {
			_ = json.Unmarshal(ev.Payload, &idlePayload)
		}
	}
	errIdx := slices.Index(types, "session.error")
	usageIdx := slices.Index(types, "session.usage")
	idleIdx := slices.Index(types, "session.status_idle")
	if errIdx < 0 || usageIdx <= errIdx || idleIdx <= usageIdx {
		t.Fatalf("unexpected settled event order: %v", types)
	}
	errBody, _ := errPayload["error"].(map[string]any)
	retryStatus, _ := errBody["retry_status"].(map[string]any)
	if errBody["type"] != "model_rate_limited_error" || retryStatus["type"] != "exhausted" {
		t.Fatalf("unexpected session.error payload: %+v", errPayload)
	}
	stopReason, _ := idlePayload["stop_reason"].(map[string]any)
	if stopReason["type"] != "retries_exhausted" {
		t.Fatalf("unexpected session.status_idle payload: %+v", idlePayload)
	}
}

func TestHarnessStepRejectedSettlesWithoutModelStartPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	ref := initial.Lease.Ref

	events, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelRejected, nil, &HarnessModelCompletion{
		RejectReason: "policy blocked",
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "completed" {
		t.Fatalf("turn state = %q, %v; want completed", state, err)
	}
	if _, found, err := store.FindHarnessTurn(ctx, ref); err != nil || found {
		t.Fatalf("harness_turns after reject = (found=%t, err=%v), want deleted", found, err)
	}
	var idlePayload map[string]any
	for _, ev := range events {
		if ev.EventType == "session.error" || ev.EventType == "span.model_request_start" || ev.EventType == "span.model_request_end" {
			t.Fatalf("unexpected event %q for rejected step", ev.EventType)
		}
		if ev.EventType == "session.status_idle" {
			_ = json.Unmarshal(ev.Payload, &idlePayload)
		}
	}
	stopReason, _ := idlePayload["stop_reason"].(map[string]any)
	if stopReason["type"] != "end_turn" {
		t.Fatalf("unexpected session.status_idle payload: %+v", idlePayload)
	}
}

func NewMainTraceFixture(t *testing.T) (*DB, HarnessTurnRef, *sql.DB) {
	t.Helper()
	_, database, store, ref := newHarnessControlInput(t)
	return store, ref, database
}

func TestHarnessTerminalErrorRequiresStartPostgres(t *testing.T) {
	ctx, _, store, initial := newHarnessControlTurn(t)
	_, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelTerminalError, nil, &HarnessModelCompletion{ErrorType: "model_rate_limited_error"})
	if !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("terminal error without start: %v", err)
	}
}

func TestHarnessStepFailureRecoveryPostgres(t *testing.T) {
	ctx, _, store, claim := newHarnessControlTurn(t)
	ref := claim.Lease.Ref
	for i, release := range []func(context.Context, HarnessTurnLease) error{store.HandoffHarnessTurn, store.ReleaseHarnessTurn, store.ReleaseHarnessTurn} {
		if err := release(ctx, claim.Lease); err != nil {
			t.Fatal(err)
		}
		delivery, err := recoveryTestDelivery(ctx, store, ref)
		if err != nil {
			t.Fatal(err)
		}
		previous := claim
		claim, err = store.ClaimHarnessTurn(ctx, ref, delivery, uuid.NewString(), time.Now().Add(time.Minute))
		if err != nil || claim.Attempts != i+1 {
			t.Fatalf("attempts=%d err=%v", claim.Attempts, err)
		}
		if _, err = store.RecordHarnessModelEvents(ctx, previous.Lease, previous.CodeSession, HarnessModelStepFailure, nil, nil); !errors.Is(err, ErrWorkerEpochMismatch) {
			t.Fatalf("stale lease: %v", err)
		}
	}
	events, err := store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, HarnessModelStepFailure, nil, &HarnessModelCompletion{ErrorType: "api_error"})
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.HarnessTurnState(ctx, ref)
	if err != nil || state != "failed" || !slices.ContainsFunc(events, func(e SessionEvent) bool { return e.EventType == "session.error" }) {
		t.Fatalf("state=%s err=%v events=%d", state, err, len(events))
	}
}
