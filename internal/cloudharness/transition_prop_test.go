package cloudharness

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

func allTurnPhases() []TurnPhase {
	return []TurnPhase{
		TurnPhaseNone,
		TurnPhasePending,
		TurnPhaseRunning,
		TurnPhaseWaitingChoice,
		TurnPhaseWaitingTool,
		TurnPhaseWaitingSubagent,
		TurnPhaseWaitingBudget,
		TurnPhaseCompleted,
		TurnPhaseFailed,
		TurnPhaseInterrupted,
	}
}

func allTurnTaskKinds() []TurnTaskKind {
	return []TurnTaskKind{
		TurnTaskNone,
		TurnTaskModel,
		TurnTaskTool,
		TurnTaskSubagent,
		TurnTaskCompaction,
		TurnTaskCompactionContinue,
		TurnTaskContinue,
	}
}

func isTerminalTurnPhase(phase TurnPhase) bool {
	return phase == TurnPhaseCompleted || phase == TurnPhaseFailed || phase == TurnPhaseInterrupted
}

func isModelEligibleTaskKind(kind TurnTaskKind) bool {
	return kind != TurnTaskCompaction && kind != TurnTaskTool && kind != TurnTaskSubagent
}

func isToolEligibleTaskKind(kind TurnTaskKind) bool {
	return kind == TurnTaskNone || kind == TurnTaskTool
}

func refAllDone(items []ToolBatchItem) bool {
	for _, item := range items {
		if !item.Completed {
			return false
		}
	}
	return true
}

func refSelectNextToolBatchItem(items []ToolBatchItem) (string, bool, toolBatchNextKind) {
	type indexedItem struct {
		idx  int
		item ToolBatchItem
	}
	var syncItems []indexedItem
	var asyncItems []indexedItem
	var subagentItems []indexedItem
	for idx, item := range items {
		if item.Completed {
			continue
		}
		switch {
		case item.WaitingSubagent:
			subagentItems = append(subagentItems, indexedItem{idx: idx, item: item})
		case item.AsyncExecute:
			asyncItems = append(asyncItems, indexedItem{idx: idx, item: item})
		default:
			syncItems = append(syncItems, indexedItem{idx: idx, item: item})
		}
	}
	if len(syncItems) > 0 {
		firstSync := syncItems[0]
		if firstSync.item.Denied || len(asyncItems) == 0 || firstSync.idx < asyncItems[0].idx {
			return firstSync.item.ID, false, toolBatchNextTool
		}
		return asyncItems[0].item.ID, true, toolBatchNextTool
	}
	if len(asyncItems) > 0 {
		return asyncItems[0].item.ID, true, toolBatchNextTool
	}
	if len(subagentItems) > 0 {
		return subagentItems[0].item.ID, false, toolBatchNextSubagent
	}
	return "", false, toolBatchNextModel
}

func drawTurnState(t *rapid.T) TurnState {
	return TurnState{
		Phase:             rapid.SampledFrom(allTurnPhases()).Draw(t, "phase"),
		TaskKind:          rapid.SampledFrom(allTurnTaskKinds()).Draw(t, "task_kind"),
		Active:            rapid.Bool().Draw(t, "active"),
		IsChild:           rapid.Bool().Draw(t, "is_child"),
		CompactAfterTools: rapid.Bool().Draw(t, "compact_after_tools"),
		CompactContinue:   rapid.Bool().Draw(t, "compact_continue"),
		CanAutoCompact:    rapid.Bool().Draw(t, "can_auto_compact"),
		CanContinueTurn:   rapid.Bool().Draw(t, "can_continue_turn"),
	}
}

func drawToolBatchItems(t *rapid.T, maxLen int) []ToolBatchItem {
	n := rapid.IntRange(0, maxLen).Draw(t, "items_len")
	items := make([]ToolBatchItem, n)
	for i := range n {
		items[i] = ToolBatchItem{
			ID:              "tool-" + string(rune('a'+i)),
			Completed:       rapid.Bool().Draw(t, "completed"),
			WaitingSubagent: rapid.Bool().Draw(t, "waiting_subagent"),
			AsyncExecute:    rapid.Bool().Draw(t, "async_execute"),
			Denied:          rapid.Bool().Draw(t, "denied"),
		}
	}
	return items
}

func drawPendingWork(t *rapid.T) Work {
	switch rapid.IntRange(0, 4).Draw(t, "pending_work_kind") {
	case 0:
		return nil
	case 1:
		return UserChoiceWork{}
	case 2:
		return ApprovalWork{}
	case 3:
		return ToolWork{}
	default:
		return ModelWork{}
	}
}

func drawModelOutcomeEvent(t *rapid.T) ModelOutcomeEvent {
	outcomes := []ModelOutcomeKind{
		0,
		ModelOutcomeEnd,
		ModelOutcomeRejected,
		ModelOutcomeTerminalError,
		ModelOutcomeRetryableError,
	}
	return ModelOutcomeEvent{
		Outcome:             rapid.SampledFrom(outcomes).Draw(t, "model_outcome"),
		Pending:             drawPendingWork(t),
		HasContinueMessages: rapid.Bool().Draw(t, "has_continue_messages"),
		CompactRequested:    rapid.Bool().Draw(t, "compact_requested"),
		Attempts:            rapid.IntRange(0, 6).Draw(t, "attempts"),
		MaxAttempts:         rapid.IntRange(0, 6).Draw(t, "max_attempts"),
	}
}

func drawToolBatchEvent(t *rapid.T) ToolBatchEvent {
	triggers := []ToolBatchTrigger{
		0,
		ToolBatchTriggerSyncComplete,
		ToolBatchTriggerParkAsync,
		ToolBatchTriggerAsyncEvent,
		ToolBatchTriggerChoiceResolved,
		ToolBatchTriggerSubagentSettled,
	}
	return ToolBatchEvent{
		Trigger:        rapid.SampledFrom(triggers).Draw(t, "tool_trigger"),
		Items:          drawToolBatchItems(t, 6),
		FallbackToolID: rapid.SampledFrom([]string{"", "fallback-1"}).Draw(t, "fallback_tool_id"),
	}
}

func drawCompactionOutcomeEvent(t *rapid.T) CompactionOutcomeEvent {
	return CompactionOutcomeEvent{
		Terminal:    rapid.Bool().Draw(t, "terminal"),
		Succeeded:   rapid.Bool().Draw(t, "succeeded"),
		Attempts:    rapid.IntRange(0, 6).Draw(t, "attempts"),
		MaxAttempts: rapid.IntRange(0, 6).Draw(t, "max_attempts"),
	}
}

func drawTurnEvent(t *rapid.T) TurnEvent {
	switch rapid.IntRange(0, 3).Draw(t, "event_kind") {
	case 0:
		return drawModelOutcomeEvent(t)
	case 1:
		return drawToolBatchEvent(t)
	case 2:
		return drawCompactionOutcomeEvent(t)
	default:
		return TurnInterruptEvent{
			WakeParent: rapid.Bool().Draw(t, "wake_parent"),
		}
	}
}

func assertDecisionStructure(t *rapid.T, state TurnState, event TurnEvent, dec TurnDecision) {
	if dec.WakeParent && dec.SettleWaitingParent {
		t.Fatalf("WakeParent and SettleWaitingParent both true: state=%+v event=%#v dec=%+v", state, event, dec)
	}
	if !state.IsChild && (dec.WakeParent || dec.SettleWaitingParent) {
		t.Fatalf("root turn produced parent wake flags: state=%+v event=%#v dec=%+v", state, event, dec)
	}
	if dec.CompactAfterTools && !state.CanAutoCompact {
		t.Fatalf("CompactAfterTools set without CanAutoCompact: state=%+v event=%#v dec=%+v", state, event, dec)
	}
	switch dec.Action {
	case TurnActionNoop:
		if dec != (TurnDecision{Action: TurnActionNoop}) {
			t.Fatalf("TurnActionNoop has non-zero fields: %+v", dec)
		}
	case TurnActionParkChoice:
		if dec.NextPhase != TurnPhaseWaitingChoice || dec.NextTaskKind != TurnTaskNone {
			t.Fatalf("TurnActionParkChoice invalid: %+v", dec)
		}
	case TurnActionRunTool:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskTool {
			t.Fatalf("TurnActionRunTool invalid: %+v", dec)
		}
	case TurnActionResumeTool:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskTool || dec.Advance != AdvanceWithWake {
			t.Fatalf("TurnActionResumeTool invalid: %+v", dec)
		}
	case TurnActionParkTool:
		if dec.NextPhase != TurnPhaseWaitingTool || dec.NextTaskKind != TurnTaskNone {
			t.Fatalf("TurnActionParkTool invalid: %+v", dec)
		}
	case TurnActionWaitSubagent:
		if dec.NextPhase != TurnPhaseWaitingSubagent || dec.NextTaskKind != TurnTaskSubagent {
			t.Fatalf("TurnActionWaitSubagent invalid: %+v", dec)
		}
	case TurnActionRunModel:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskModel {
			t.Fatalf("TurnActionRunModel invalid: %+v", dec)
		}
	case TurnActionContinueTurn:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskContinue || !state.CanContinueTurn {
			t.Fatalf("TurnActionContinueTurn invalid: state=%+v dec=%+v", state, dec)
		}
	case TurnActionStartCompaction:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskCompaction || !state.CanAutoCompact {
			t.Fatalf("TurnActionStartCompaction invalid: state=%+v dec=%+v", state, dec)
		}
	case TurnActionContinueCompaction:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskCompactionContinue {
			t.Fatalf("TurnActionContinueCompaction invalid: %+v", dec)
		}
	case TurnActionCompleteSubagent:
		if !state.IsChild || (dec.NextPhase != TurnPhaseCompleted && dec.NextPhase != TurnPhaseFailed) || dec.NextTaskKind != TurnTaskNone || dec.NextToolID != "" {
			t.Fatalf("TurnActionCompleteSubagent invalid: state=%+v dec=%+v", state, dec)
		}
	case TurnActionCompleteTurn:
		if state.IsChild || dec.NextPhase != TurnPhaseCompleted || dec.StopReason == "" || dec.NextTaskKind != TurnTaskNone || dec.NextToolID != "" {
			t.Fatalf("TurnActionCompleteTurn invalid: state=%+v dec=%+v", state, dec)
		}
	case TurnActionFailTurn:
		if state.IsChild || dec.NextPhase != TurnPhaseFailed || dec.StopReason == "" || dec.NextTaskKind != TurnTaskNone || dec.NextToolID != "" {
			t.Fatalf("TurnActionFailTurn invalid: state=%+v dec=%+v", state, dec)
		}
	case TurnActionRetryTurn:
		if dec.NextPhase != TurnPhasePending || dec.NextTaskKind != TurnTaskNone {
			t.Fatalf("TurnActionRetryTurn invalid: %+v", dec)
		}
	case TurnActionInterruptActive, TurnActionCancelQueued:
		if dec.NextPhase != TurnPhaseInterrupted || dec.StopReason != "interrupted" ||
			dec.NextTaskKind != TurnTaskNone || dec.NextToolID != "" ||
			dec.CompactAfterTools || dec.CompactContinue || dec.AppendToolResults ||
			dec.BatchReady || dec.Advance != AdvanceNone {
			t.Fatalf("interrupt action left dirty fields: %+v", dec)
		}
	default:
		t.Fatalf("unknown TurnAction: %d", dec.Action)
	}
}

func assertModelOutcomeInvariants(t *rapid.T, state TurnState, ev ModelOutcomeEvent, dec TurnDecision, err error) {
	if state.Phase != TurnPhaseRunning || !isModelEligibleTaskKind(state.TaskKind) {
		if !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("expected ErrUnexpectedEvent for model outcome in state=%+v, got (%+v, %v)", state, dec, err)
		}
		return
	}
	switch ev.Outcome {
	case ModelOutcomeEnd:
		if _, isChoice := ev.Pending.(UserChoiceWork); isChoice && state.IsChild {
			if !errors.Is(err, ErrUnexpectedInput) {
				t.Fatalf("child thread UserChoiceWork expected ErrUnexpectedInput, got (%+v, %v)", dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for valid ModelOutcomeEnd: %v", err)
		}
		shouldCompact := ev.CompactRequested && state.CanAutoCompact
		switch ev.Pending.(type) {
		case UserChoiceWork, ApprovalWork:
			if dec.Action != TurnActionParkChoice || dec.CompactAfterTools != shouldCompact {
				t.Fatalf("choice/approval priority violated: state=%+v ev=%+v dec=%+v", state, ev, dec)
			}
		case ToolWork:
			if dec.Action != TurnActionRunTool || dec.CompactAfterTools != shouldCompact {
				t.Fatalf("tool work priority violated: state=%+v ev=%+v dec=%+v", state, ev, dec)
			}
		default:
			if ev.HasContinueMessages && state.CanContinueTurn {
				if dec.Action != TurnActionContinueTurn {
					t.Fatalf("turn continuation priority violated: state=%+v ev=%+v dec=%+v", state, ev, dec)
				}
			} else if shouldCompact {
				if dec.Action != TurnActionStartCompaction || dec.CompactContinue {
					t.Fatalf("end-of-turn compaction violated: state=%+v ev=%+v dec=%+v", state, ev, dec)
				}
			} else if state.IsChild {
				if dec.Action != TurnActionCompleteSubagent || dec.NextPhase != TurnPhaseCompleted {
					t.Fatalf("child natural completion violated: dec=%+v", dec)
				}
			} else if dec.Action != TurnActionCompleteTurn || dec.NextPhase != TurnPhaseCompleted || dec.StopReason != "end_turn" {
				t.Fatalf("root natural completion violated: dec=%+v", dec)
			}
		}
	case ModelOutcomeRejected:
		if err != nil {
			t.Fatalf("unexpected error for ModelOutcomeRejected: %v", err)
		}
		if state.IsChild {
			if dec.Action != TurnActionCompleteSubagent || dec.NextPhase != TurnPhaseCompleted {
				t.Fatalf("child rejection must complete subagent, got %+v", dec)
			}
		} else if dec.Action != TurnActionCompleteTurn || !dec.SettleFailedHistory {
			t.Fatalf("root rejection must complete turn with SettleFailedHistory, got %+v", dec)
		}
	case ModelOutcomeTerminalError:
		if err != nil {
			t.Fatalf("unexpected error for ModelOutcomeTerminalError: %v", err)
		}
		assertExhaustedDecision(t, state, dec)
	case ModelOutcomeRetryableError:
		if err != nil {
			t.Fatalf("unexpected error for ModelOutcomeRetryableError: %v", err)
		}
		if ev.Attempts < ev.MaxAttempts {
			if dec.Action != TurnActionRetryTurn || dec.SettleFailedHistory {
				t.Fatalf("retryable error with remaining budget must retry, got %+v", dec)
			}
		} else {
			assertExhaustedDecision(t, state, dec)
		}
	default:
		if !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("unknown model outcome expected ErrUnexpectedEvent, got (%+v, %v)", dec, err)
		}
	}
}

func assertExhaustedDecision(t *rapid.T, state TurnState, dec TurnDecision) {
	if state.IsChild {
		if dec.Action != TurnActionCompleteSubagent || dec.NextPhase != TurnPhaseFailed {
			t.Fatalf("child exhausted must CompleteSubagent(Failed), got %+v", dec)
		}
		return
	}
	if dec.Action != TurnActionFailTurn || dec.NextPhase != TurnPhaseFailed || dec.StopReason != "retries_exhausted" || !dec.SettleFailedHistory {
		t.Fatalf("root exhausted must FailTurn(Failed, retries_exhausted, SettleFailedHistory), got %+v", dec)
	}
}

func assertCompactionOutcomeInvariants(t *rapid.T, state TurnState, ev CompactionOutcomeEvent, dec TurnDecision, err error) {
	if state.Phase != TurnPhaseRunning || state.TaskKind != TurnTaskCompaction {
		if !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("compaction outcome outside Running+Compaction must fail with ErrUnexpectedEvent, got (%+v, %v)", dec, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected error for valid CompactionOutcomeEvent: %v", err)
	}
	if !ev.Succeeded {
		if !ev.Terminal && ev.Attempts < ev.MaxAttempts {
			if dec.Action != TurnActionRetryTurn {
				t.Fatalf("failed compaction with budget must retry, got %+v", dec)
			}
			return
		}
		if state.IsChild {
			if dec.Action != TurnActionCompleteSubagent || dec.NextPhase != TurnPhaseFailed {
				t.Fatalf("child exhausted compaction must CompleteSubagent(Failed), got %+v", dec)
			}
		} else if dec.Action != TurnActionFailTurn || dec.NextPhase != TurnPhaseFailed {
			t.Fatalf("root exhausted compaction must FailTurn(Failed), got %+v", dec)
		}
		return
	}
	if state.CompactContinue {
		if dec.Action != TurnActionContinueCompaction || dec.NextTaskKind != TurnTaskCompactionContinue {
			t.Fatalf("CompactContinue must produce ContinueCompaction, got %+v", dec)
		}
		return
	}
	if state.IsChild {
		if dec.Action != TurnActionCompleteSubagent || dec.NextPhase != TurnPhaseCompleted {
			t.Fatalf("child compaction end must CompleteSubagent(Completed), got %+v", dec)
		}
	} else if dec.Action != TurnActionCompleteTurn || dec.NextPhase != TurnPhaseCompleted {
		t.Fatalf("root compaction end must CompleteTurn(Completed), got %+v", dec)
	}
}

func assertInterruptInvariants(t *rapid.T, state TurnState, ev TurnInterruptEvent, dec TurnDecision, err error) {
	if err != nil {
		t.Fatalf("TurnInterruptEvent must never return error, got %v for state=%+v", err, state)
	}
	if state.Active {
		if dec.Action != TurnActionInterruptActive {
			t.Fatalf("active state interrupt must return InterruptActive, got %+v for state=%+v", dec, state)
		}
		if state.IsChild && ev.WakeParent {
			if dec.WakeParent == dec.SettleWaitingParent {
				t.Fatalf("active child interrupt with WakeParent must set exactly one of WakeParent/SettleWaitingParent, got %+v", dec)
			}
			if state.Phase == TurnPhaseWaitingChoice && !dec.SettleWaitingParent {
				t.Fatalf("waiting_choice child interrupt must set SettleWaitingParent, got %+v", dec)
			}
			if state.Phase != TurnPhaseWaitingChoice && !dec.WakeParent {
				t.Fatalf("non-waiting_choice child interrupt must set WakeParent, got %+v", dec)
			}
		} else if dec.WakeParent || dec.SettleWaitingParent {
			t.Fatalf("interrupt should not wake parent for state=%+v ev=%+v dec=%+v", state, ev, dec)
		}
		return
	}
	if dec.Action != TurnActionCancelQueued {
		t.Fatalf("inactive state interrupt must return CancelQueued, got %+v", dec)
	}
	if dec.SettleWaitingParent {
		t.Fatalf("inactive interrupt must not set SettleWaitingParent, got %+v", dec)
	}
	wantWake := state.IsChild && ev.WakeParent
	if dec.WakeParent != wantWake {
		t.Fatalf("inactive interrupt WakeParent=%v, want %v", dec.WakeParent, wantWake)
	}
}

func assertToolBatchInvariants(t *rapid.T, state TurnState, ev ToolBatchEvent, dec TurnDecision, err error) {
	allDone := refAllDone(ev.Items)
	wantCompact := state.CompactAfterTools && state.CanAutoCompact
	expectedNextID, expectedNextAsync, expectedNextKind := refSelectNextToolBatchItem(ev.Items)

	switch ev.Trigger {
	case ToolBatchTriggerSyncComplete:
		if state.Phase != TurnPhaseRunning || !isToolEligibleTaskKind(state.TaskKind) {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("sync complete in invalid state=%+v expected ErrUnexpectedEvent, got (%+v, %v)", state, dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for sync complete: %v", err)
		}
		if allDone {
			assertBatchCompletionAction(t, dec, wantCompact, AdvanceNone, false, ev.FallbackToolID)
		} else if dec.NextToolID != expectedNextID {
			t.Fatalf("sync complete NextToolID=%q, want %q", dec.NextToolID, expectedNextID)
		}
	case ToolBatchTriggerParkAsync:
		if state.Phase != TurnPhaseRunning || state.TaskKind != TurnTaskTool {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("park async in invalid state=%+v expected ErrUnexpectedEvent, got (%+v, %v)", state, dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for park async: %v", err)
		}
		if len(ev.Items) == 0 && (dec.Action != TurnActionParkTool || dec.NextToolID != ev.FallbackToolID) {
			t.Fatalf("empty park async must ParkTool with FallbackToolID, got %+v", dec)
		}
		if len(ev.Items) > 0 {
			if expectedNextKind == toolBatchNextTool && !expectedNextAsync && (dec.Action != TurnActionRunTool || dec.NextToolID != expectedNextID) {
				t.Fatalf("park async with sync next item must RunTool(%q), got %+v", expectedNextID, dec)
			}
			if expectedNextKind == toolBatchNextTool && expectedNextAsync && (dec.Action != TurnActionParkTool || dec.NextToolID != expectedNextID) {
				t.Fatalf("park async with async next item must ParkTool(%q), got %+v", expectedNextID, dec)
			}
			if expectedNextKind == toolBatchNextSubagent && (dec.Action != TurnActionWaitSubagent || dec.NextToolID != expectedNextID) {
				t.Fatalf("park async with subagent next item must WaitSubagent(%q), got %+v", expectedNextID, dec)
			}
		}
	case ToolBatchTriggerAsyncEvent:
		validPhase := state.Phase == TurnPhaseWaitingTool || state.Phase == TurnPhaseWaitingSubagent ||
			((state.Phase == TurnPhaseRunning || state.Phase == TurnPhasePending) && isToolEligibleTaskKind(state.TaskKind))
		if !validPhase {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("async event in invalid state=%+v expected ErrUnexpectedEvent, got (%+v, %v)", state, dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for async event: %v", err)
		}
		if allDone {
			if state.Phase == TurnPhaseRunning || state.Phase == TurnPhasePending {
				assertBatchCompletionAction(t, dec, wantCompact, AdvanceInPlace, state.Phase == TurnPhaseRunning, ev.FallbackToolID)
			} else {
				assertBatchCompletionAction(t, dec, wantCompact, AdvanceWithWake, false, ev.FallbackToolID)
			}
		} else if dec.Action != TurnActionNoop && dec.NextToolID != expectedNextID {
			t.Fatalf("async event NextToolID=%q, want %q", dec.NextToolID, expectedNextID)
		}
	case ToolBatchTriggerChoiceResolved:
		if state.Phase != TurnPhaseWaitingChoice {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("choice resolved outside WaitingChoice expected ErrUnexpectedEvent, got (%+v, %v)", dec, err)
			}
			return
		}
		if expectedNextKind == toolBatchNextSubagent {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("choice resolved with WaitingSubagent expected ErrUnexpectedEvent, got (%+v, %v)", dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for choice resolved: %v", err)
		}
		if allDone {
			assertBatchCompletionAction(t, dec, wantCompact, AdvanceWithWake, false, ev.FallbackToolID)
		} else if dec.Action != TurnActionResumeTool || dec.NextToolID != expectedNextID {
			t.Fatalf("choice resolved with pending tool must ResumeTool(%q), got %+v", expectedNextID, dec)
		}
	case ToolBatchTriggerSubagentSettled:
		if state.Phase == TurnPhaseNone {
			if !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("subagent settled in PhaseNone expected ErrUnexpectedEvent, got (%+v, %v)", dec, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for subagent settled: %v", err)
		}
		if !allDone {
			if dec.Action != TurnActionNoop {
				t.Fatalf("subagent settled with incomplete items must Noop, got %+v", dec)
			}
			return
		}
		switch state.Phase {
		case TurnPhaseWaitingSubagent, TurnPhaseWaitingTool:
			assertBatchCompletionAction(t, dec, wantCompact, AdvanceWithWake, false, ev.FallbackToolID)
		case TurnPhaseRunning, TurnPhasePending:
			if state.TaskKind == TurnTaskTool {
				assertBatchCompletionAction(t, dec, wantCompact, AdvanceInPlace, false, ev.FallbackToolID)
			} else if dec.Action != TurnActionNoop {
				t.Fatalf("subagent settled during non-tool %s/%s must Noop, got %+v", state.Phase, state.TaskKind, dec)
			}
		default:
			if dec.Action != TurnActionNoop {
				t.Fatalf("subagent settled in phase %s must Noop, got %+v", state.Phase, dec)
			}
		}
	default:
		if !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("unknown tool trigger expected ErrUnexpectedEvent, got (%+v, %v)", dec, err)
		}
	}
}

func assertBatchCompletionAction(t *rapid.T, dec TurnDecision, wantCompact bool, wantAdvance AdvanceMode, wantBatchReady bool, wantToolID string) {
	if dec.Advance != wantAdvance || dec.BatchReady != wantBatchReady || dec.NextToolID != wantToolID {
		t.Fatalf("batch completion mismatch: got (advance=%v, ready=%v, tool=%q), want (%v, %v, %q)",
			dec.Advance, dec.BatchReady, dec.NextToolID, wantAdvance, wantBatchReady, wantToolID)
	}
	if wantCompact {
		if dec.Action != TurnActionStartCompaction || !dec.CompactContinue || !dec.AppendToolResults {
			t.Fatalf("batch completion expected StartCompaction(CompactContinue=true, AppendToolResults=true), got %+v", dec)
		}
		return
	}
	if dec.Action != TurnActionRunModel || dec.CompactContinue || dec.AppendToolResults {
		t.Fatalf("batch completion expected RunModel, got %+v", dec)
	}
}

func TestPropSelectNextToolBatchItem(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		items := drawToolBatchItems(t, 10)
		snapshot := append([]ToolBatchItem(nil), items...)

		id, isAsync, kind := selectNextToolBatchItem(items)
		if !slices.Equal(items, snapshot) {
			t.Fatalf("selectNextToolBatchItem mutated input slice")
		}
		id2, isAsync2, kind2 := selectNextToolBatchItem(items)
		if id != id2 || isAsync != isAsync2 || kind != kind2 {
			t.Fatalf("selectNextToolBatchItem is not deterministic")
		}

		hasIncomplete := !refAllDone(items)
		if !hasIncomplete {
			if kind != toolBatchNextModel || id != "" || isAsync {
				t.Fatalf("all-completed batch should select model, got (%q, %v, %d)", id, isAsync, kind)
			}
			return
		}
		wantID, wantAsync, wantKind := refSelectNextToolBatchItem(items)
		if id != wantID || isAsync != wantAsync || kind != wantKind {
			t.Fatalf("selectNextToolBatchItem=%q/%v/%d != ref=%q/%v/%d for %+v",
				id, isAsync, kind, wantID, wantAsync, wantKind, items)
		}

		var hasNonSubagent bool
		var found *ToolBatchItem
		for i := range items {
			item := &items[i]
			if item.ID == id {
				found = item
			}
			if item.Completed {
				continue
			}
			if !item.WaitingSubagent {
				hasNonSubagent = true
			}
		}

		if found == nil || found.Completed {
			t.Fatalf("selected item %q not found or already completed in %+v", id, items)
		}
		if hasNonSubagent && kind != toolBatchNextTool {
			t.Fatalf("expected toolBatchNextTool when non-subagent incomplete exists, got %d", kind)
		}
		if !hasNonSubagent && kind != toolBatchNextSubagent {
			t.Fatalf("expected toolBatchNextSubagent when only waiting subagents remain, got %d", kind)
		}
		if kind == toolBatchNextTool && found.AsyncExecute != isAsync {
			t.Fatalf("isAsync=%v does not match item %+v", isAsync, *found)
		}
		var firstSync *ToolBatchItem
		for i := range items {
			item := &items[i]
			if item.Completed || item.WaitingSubagent || item.AsyncExecute {
				continue
			}
			firstSync = item
			break
		}
		if firstSync != nil && firstSync.Denied {
			if id != firstSync.ID || isAsync || kind != toolBatchNextTool {
				t.Fatalf("first sync item %+v is denied and must take priority over async items, got (%q, %v, %d) in %+v",
					*firstSync, id, isAsync, kind, items)
			}
		}
	})
}

func TestPropReduceSingleStepInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		state := drawTurnState(t)
		event := drawTurnEvent(t)

		dec, err := Reduce(state, event)
		if err == nil {
			assertDecisionStructure(t, state, event, dec)
			if isTerminalTurnPhase(state.Phase) && dec.Action != TurnActionNoop && !isTerminalTurnPhase(dec.NextPhase) {
				t.Fatalf("terminal state %s regressed to non-terminal %s via %#v -> %+v", state.Phase, dec.NextPhase, event, dec)
			}
		} else if !errors.Is(err, ErrUnexpectedEvent) && !errors.Is(err, ErrUnexpectedInput) {
			t.Fatalf("unexpected error type %v for state=%+v event=%#v", err, state, event)
		}

		switch ev := event.(type) {
		case ModelOutcomeEvent:
			assertModelOutcomeInvariants(t, state, ev, dec, err)
		case CompactionOutcomeEvent:
			assertCompactionOutcomeInvariants(t, state, ev, dec, err)
		case TurnInterruptEvent:
			assertInterruptInvariants(t, state, ev, dec, err)
		case ToolBatchEvent:
			assertToolBatchInvariants(t, state, ev, dec, err)
		}
	})
}

type turnStateMachine struct {
	state           TurnState
	items           []ToolBatchItem
	reachedTerminal bool
	terminalPhase   TurnPhase
}

func (m *turnStateMachine) init(t *rapid.T) {
	m.state = TurnState{
		Phase:           TurnPhasePending,
		TaskKind:        TurnTaskModel,
		Active:          true,
		IsChild:         rapid.Bool().Draw(t, "is_child"),
		CanAutoCompact:  rapid.Bool().Draw(t, "can_auto_compact"),
		CanContinueTurn: rapid.Bool().Draw(t, "can_continue_turn"),
	}
	m.items = nil
	m.reachedTerminal = false
	m.terminalPhase = TurnPhaseNone
}

func (m *turnStateMachine) applyDecision(t *rapid.T, dec TurnDecision, event TurnEvent) {
	if dec.Action == TurnActionNoop || dec.Action == TurnActionCancelQueued {
		return
	}
	m.state.Phase = dec.NextPhase
	switch dec.Action {
	case TurnActionRunTool, TurnActionResumeTool, TurnActionWaitSubagent,
		TurnActionRunModel, TurnActionContinueTurn, TurnActionStartCompaction, TurnActionContinueCompaction:
		m.state.TaskKind = dec.NextTaskKind
	case TurnActionInterruptActive, TurnActionCompleteTurn, TurnActionFailTurn, TurnActionCompleteSubagent:
		m.state.TaskKind = TurnTaskNone
	}
	if dec.Action == TurnActionParkChoice || dec.Action == TurnActionRunTool {
		if ev, ok := event.(ModelOutcomeEvent); ok && ev.Outcome == ModelOutcomeEnd {
			m.state.CompactAfterTools = dec.CompactAfterTools
			m.items = drawToolBatchItems(t, 4)
			if len(m.items) == 0 {
				m.items = []ToolBatchItem{{ID: "tool-a", AsyncExecute: rapid.Bool().Draw(t, "seed_async")}}
			}
		}
	}
	if dec.Action == TurnActionStartCompaction {
		m.state.CompactAfterTools = false
		m.state.CompactContinue = dec.CompactContinue
		m.items = nil
	}
	if dec.Action == TurnActionContinueCompaction {
		m.state.CompactContinue = false
		m.state.TaskKind = TurnTaskModel
	}
	if dec.Action == TurnActionRunModel || dec.Action == TurnActionContinueTurn {
		m.state.CompactAfterTools = false
		m.items = nil
	}
	if isTerminalTurnPhase(dec.NextPhase) {
		m.state.Active = false
		m.state.CompactAfterTools = false
		m.state.CompactContinue = false
		m.items = nil
	}
}

func (m *turnStateMachine) Claim(t *rapid.T) {
	if m.state.Phase != TurnPhasePending {
		t.Skip("phase is not pending")
	}
	m.state.Phase = TurnPhaseRunning
	if m.state.TaskKind == TurnTaskContinue || m.state.TaskKind == TurnTaskCompactionContinue {
		m.state.TaskKind = TurnTaskModel
	}
}

func (m *turnStateMachine) ModelOutcome(t *rapid.T) {
	ev := drawModelOutcomeEvent(t)
	dec, err := Reduce(m.state, ev)
	assertModelOutcomeInvariants(t, m.state, ev, dec, err)
	if err != nil {
		return
	}
	assertDecisionStructure(t, m.state, ev, dec)
	m.applyDecision(t, dec, ev)
}

func (m *turnStateMachine) ToolBatch(t *rapid.T) {
	if len(m.items) > 0 {
		idx := rapid.IntRange(0, len(m.items)-1).Draw(t, "mutate_idx")
		switch rapid.IntRange(0, 2).Draw(t, "mutate_kind") {
		case 0:
			m.items[idx].Completed = true
			m.items[idx].WaitingSubagent = false
		case 1:
			if !m.items[idx].Completed {
				m.items[idx].WaitingSubagent = true
			}
		default:
		}
	}
	triggers := []ToolBatchTrigger{
		ToolBatchTriggerSyncComplete,
		ToolBatchTriggerParkAsync,
		ToolBatchTriggerAsyncEvent,
		ToolBatchTriggerChoiceResolved,
		ToolBatchTriggerSubagentSettled,
	}
	ev := ToolBatchEvent{
		Trigger:        rapid.SampledFrom(triggers).Draw(t, "trigger"),
		Items:          append([]ToolBatchItem(nil), m.items...),
		FallbackToolID: "fallback-tool",
	}
	dec, err := Reduce(m.state, ev)
	assertToolBatchInvariants(t, m.state, ev, dec, err)
	if err != nil {
		return
	}
	assertDecisionStructure(t, m.state, ev, dec)
	m.applyDecision(t, dec, ev)
}

func (m *turnStateMachine) CompactionOutcome(t *rapid.T) {
	ev := drawCompactionOutcomeEvent(t)
	dec, err := Reduce(m.state, ev)
	assertCompactionOutcomeInvariants(t, m.state, ev, dec, err)
	if err != nil {
		return
	}
	assertDecisionStructure(t, m.state, ev, dec)
	m.applyDecision(t, dec, ev)
}

func (m *turnStateMachine) Interrupt(t *rapid.T) {
	ev := TurnInterruptEvent{WakeParent: rapid.Bool().Draw(t, "wake_parent")}
	dec, err := Reduce(m.state, ev)
	assertInterruptInvariants(t, m.state, ev, dec, err)
	if err != nil {
		return
	}
	assertDecisionStructure(t, m.state, ev, dec)
	m.applyDecision(t, dec, ev)
}

func (m *turnStateMachine) Check(t *rapid.T) {
	if m.reachedTerminal {
		if m.state.Phase != m.terminalPhase {
			t.Fatalf("terminal phase changed from %s to %s", m.terminalPhase, m.state.Phase)
		}
		if m.state.Active {
			t.Fatalf("terminal phase %s became active again", m.state.Phase)
		}
		if len(m.items) != 0 {
			t.Fatalf("terminal phase %s still has %d pending tool items", m.state.Phase, len(m.items))
		}
	}
	if isTerminalTurnPhase(m.state.Phase) {
		m.reachedTerminal = true
		m.terminalPhase = m.state.Phase
	}
	if m.state.Phase == TurnPhaseRunning && m.state.TaskKind == TurnTaskNone {
		t.Fatalf("running phase has TurnTaskNone")
	}
}

func TestPropReduceStateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &turnStateMachine{}
		m.init(t)
		t.Repeat(rapid.StateMachineActions(m))
	})
}

type childTurnSim struct {
	toolID  string
	state   TurnState
	settled bool
}

type parentChildMachine struct {
	parent         TurnState
	items          []ToolBatchItem
	children       []*childTurnSim
	parentWoken    bool
	parentTerminal bool
	wokenOnAllDone bool
}

func (m *parentChildMachine) init(t *rapid.T) {
	numChildren := rapid.IntRange(1, 3).Draw(t, "num_children")
	numExtraTools := rapid.IntRange(0, 2).Draw(t, "num_extra_tools")

	m.parent = TurnState{
		Phase:             TurnPhaseWaitingSubagent,
		TaskKind:          TurnTaskSubagent,
		Active:            true,
		IsChild:           false,
		CompactAfterTools: rapid.Bool().Draw(t, "compact_after_tools"),
		CanAutoCompact:    rapid.Bool().Draw(t, "can_auto_compact"),
	}
	if numExtraTools > 0 {
		m.parent.Phase = TurnPhaseWaitingTool
		m.parent.TaskKind = TurnTaskTool
	}
	m.items = make([]ToolBatchItem, 0, numChildren+numExtraTools)
	m.children = make([]*childTurnSim, 0, numChildren)

	for i := range numExtraTools {
		m.items = append(m.items, ToolBatchItem{
			ID:           fmt.Sprintf("async-%d", i),
			AsyncExecute: true,
		})
	}
	for i := range numChildren {
		tid := fmt.Sprintf("sub-%d", i)
		m.items = append(m.items, ToolBatchItem{
			ID:              tid,
			WaitingSubagent: true,
		})
		m.children = append(m.children, &childTurnSim{
			toolID: tid,
			state: TurnState{
				Phase:          TurnPhaseRunning,
				TaskKind:       TurnTaskModel,
				Active:         true,
				IsChild:        true,
				CanAutoCompact: false,
			},
		})
	}
	m.parentWoken = false
	m.parentTerminal = false
	m.wokenOnAllDone = false
}

func (m *parentChildMachine) markItemDone(toolID string) {
	for i := range m.items {
		if m.items[i].ID == toolID {
			m.items[i].Completed = true
			m.items[i].WaitingSubagent = false
		}
	}
}

func (m *parentChildMachine) CompleteAsyncTool(t *rapid.T) {
	if m.parentTerminal || m.parentWoken {
		t.Skip("parent already finished or woken")
	}
	candidates := make([]int, 0, len(m.items))
	for i, item := range m.items {
		if !item.Completed && item.AsyncExecute {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		t.Skip("no pending async tools")
	}
	idx := rapid.SampledFrom(candidates).Draw(t, "async_idx")
	m.items[idx].Completed = true

	ev := ToolBatchEvent{
		Trigger:        ToolBatchTriggerAsyncEvent,
		Items:          append([]ToolBatchItem(nil), m.items...),
		FallbackToolID: m.items[idx].ID,
	}
	dec, err := Reduce(m.parent, ev)
	if err != nil {
		t.Fatalf("parent async tool event failed: %v", err)
	}
	assertDecisionStructure(t, m.parent, ev, dec)
	if dec.Action == TurnActionWaitSubagent {
		m.parent.Phase = dec.NextPhase
		m.parent.TaskKind = dec.NextTaskKind
	} else if dec.Action == TurnActionRunModel || dec.Action == TurnActionStartCompaction {
		if !refAllDone(m.items) {
			t.Fatalf("parent woke early while items incomplete: %+v", m.items)
		}
		m.parentWoken = true
		m.wokenOnAllDone = true
		m.parent.Phase = dec.NextPhase
		m.parent.TaskKind = dec.NextTaskKind
	}
}

func (m *parentChildMachine) FinishChild(t *rapid.T) {
	candidates := make([]int, 0, len(m.children))
	for i, ch := range m.children {
		if !ch.settled {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		t.Skip("all children settled")
	}
	idx := rapid.SampledFrom(candidates).Draw(t, "child_idx")
	ch := m.children[idx]

	var childDec TurnDecision
	var err error
	mode := rapid.IntRange(0, 3).Draw(t, "child_finish_mode")
	switch mode {
	case 0:
		childDec, err = Reduce(ch.state, ModelOutcomeEvent{Outcome: ModelOutcomeEnd})
	case 1:
		childDec, err = Reduce(ch.state, ModelOutcomeEvent{Outcome: ModelOutcomeRejected})
	case 2:
		childDec, err = Reduce(ch.state, ModelOutcomeEvent{Outcome: ModelOutcomeTerminalError})
	default:
		childDec, err = Reduce(ch.state, TurnInterruptEvent{WakeParent: true})
	}
	if err != nil {
		t.Fatalf("child finish failed: %v", err)
	}
	if mode < 3 && childDec.Action != TurnActionCompleteSubagent {
		t.Fatalf("child natural/error finish must be CompleteSubagent, got %+v", childDec)
	}
	if mode == 3 && !childDec.WakeParent && !childDec.SettleWaitingParent {
		t.Fatalf("child interrupt with WakeParent=true must wake or settle parent, got %+v", childDec)
	}
	ch.state.Phase = childDec.NextPhase
	ch.state.Active = false
	ch.settled = true

	m.markItemDone(ch.toolID)

	if m.parentWoken {
		return
	}
	parentEv := ToolBatchEvent{
		Trigger:        ToolBatchTriggerSubagentSettled,
		Items:          append([]ToolBatchItem(nil), m.items...),
		FallbackToolID: ch.toolID,
	}
	parentDec, err := Reduce(m.parent, parentEv)
	if err != nil {
		t.Fatalf("parent subagent settled failed: %v", err)
	}
	assertDecisionStructure(t, m.parent, parentEv, parentDec)

	allDone := refAllDone(m.items)
	if m.parentTerminal {
		if parentDec.Action != TurnActionNoop {
			t.Fatalf("terminal parent must noop on late child settle, got %+v", parentDec)
		}
		return
	}
	if !allDone {
		if parentDec.Action != TurnActionNoop {
			t.Fatalf("parent woke before all children/tools finished: items=%+v dec=%+v", m.items, parentDec)
		}
		return
	}
	wantAction := TurnActionRunModel
	if m.parent.CompactAfterTools && m.parent.CanAutoCompact {
		wantAction = TurnActionStartCompaction
	}
	if parentDec.Action != wantAction || parentDec.Advance != AdvanceWithWake {
		t.Fatalf("all children/tools finished but parent failed to wake with %v: got %+v (parent=%+v)", wantAction, parentDec, m.parent)
	}
	m.parentWoken = true
	m.wokenOnAllDone = true
	m.parent.Phase = parentDec.NextPhase
	m.parent.TaskKind = parentDec.NextTaskKind
}

func (m *parentChildMachine) InterruptParent(t *rapid.T) {
	if m.parentTerminal {
		t.Skip("parent already terminal")
	}
	dec, err := Reduce(m.parent, TurnInterruptEvent{})
	if err != nil {
		t.Fatalf("parent interrupt failed: %v", err)
	}
	assertInterruptInvariants(t, m.parent, TurnInterruptEvent{}, dec, err)
	m.parent.Phase = TurnPhaseInterrupted
	m.parent.TaskKind = TurnTaskNone
	m.parent.Active = false
	m.parentTerminal = true
}

func (m *parentChildMachine) LateDuplicateSettle(t *rapid.T) {
	ch := rapid.SampledFrom(m.children).Draw(t, "late_child")
	parentEv := ToolBatchEvent{
		Trigger:        ToolBatchTriggerSubagentSettled,
		Items:          append([]ToolBatchItem(nil), m.items...),
		FallbackToolID: ch.toolID,
	}
	dec, err := Reduce(m.parent, parentEv)
	if err != nil {
		t.Fatalf("late subagent settle failed: %v", err)
	}
	assertDecisionStructure(t, m.parent, parentEv, dec)
	if m.parentTerminal || m.parentWoken || !refAllDone(m.items) {
		if dec.Action != TurnActionNoop {
			t.Fatalf("late/duplicate settle must noop when terminal=%v woken=%v incomplete=%v, got %+v",
				m.parentTerminal, m.parentWoken, !refAllDone(m.items), dec)
		}
	}
}

func (m *parentChildMachine) Check(t *rapid.T) {
	allDone := refAllDone(m.items)
	if !allDone && m.parentWoken {
		t.Fatalf("parent woke while incomplete items remain: %+v", m.items)
	}
	if allDone && !m.parentTerminal && !m.wokenOnAllDone {
		t.Fatalf("all items and children completed on active parent without waking parent: parent=%+v items=%+v", m.parent, m.items)
	}
}

func TestPropParentChildWakeupStateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := &parentChildMachine{}
		m.init(t)
		t.Repeat(rapid.StateMachineActions(m))
	})
}
