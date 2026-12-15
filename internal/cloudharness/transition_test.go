package cloudharness

import (
	"errors"
	"testing"
)

type unknownTurnEvent struct{}

func (unknownTurnEvent) turnEvent() {}

func TestReduceUnexpectedEvent(t *testing.T) {
	if _, err := Reduce(TurnState{}, nil); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("expected ErrUnexpectedEvent for nil event, got %v", err)
	}
	if _, err := Reduce(TurnState{}, unknownTurnEvent{}); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("expected ErrUnexpectedEvent for unknown event, got %v", err)
	}
	if _, err := Reduce(TurnState{Phase: TurnPhaseRunning}, ModelOutcomeEvent{}); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("expected ErrUnexpectedEvent for zero model outcome, got %v", err)
	}
	if _, err := Reduce(TurnState{Phase: TurnPhaseRunning}, ToolBatchEvent{}); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("expected ErrUnexpectedEvent for zero tool batch trigger, got %v", err)
	}
}

func TestReduceModelOutcomePriorities(t *testing.T) {
	tests := []struct {
		name      string
		state     TurnState
		event     ModelOutcomeEvent
		want      TurnDecision
		wantError error
	}{
		{
			name: "user choice beats continuation and compaction",
			state: TurnState{
				Phase:           TurnPhaseRunning,
				CanAutoCompact:  true,
				CanContinueTurn: true,
			},
			event: ModelOutcomeEvent{
				Outcome:             ModelOutcomeEnd,
				Pending:             UserChoiceWork{},
				HasContinueMessages: true,
				CompactRequested:    true,
			},
			want: TurnDecision{
				Action:            TurnActionParkChoice,
				NextPhase:         TurnPhaseWaitingChoice,
				CompactAfterTools: true,
			},
		},
		{
			name: "child thread rejects user choice",
			state: TurnState{
				Phase:   TurnPhaseRunning,
				IsChild: true,
			},
			event: ModelOutcomeEvent{
				Outcome: ModelOutcomeEnd,
				Pending: UserChoiceWork{},
			},
			wantError: ErrUnexpectedInput,
		},
		{
			name: "approval marks compact after tools only when budget allows",
			state: TurnState{
				Phase:          TurnPhaseRunning,
				CanAutoCompact: false,
			},
			event: ModelOutcomeEvent{
				Outcome:          ModelOutcomeEnd,
				Pending:          ApprovalWork{},
				CompactRequested: true,
			},
			want: TurnDecision{
				Action:            TurnActionParkChoice,
				NextPhase:         TurnPhaseWaitingChoice,
				CompactAfterTools: false,
			},
		},
		{
			name: "tool work runs tool and defers compaction",
			state: TurnState{
				Phase:          TurnPhaseRunning,
				CanAutoCompact: true,
			},
			event: ModelOutcomeEvent{
				Outcome:          ModelOutcomeEnd,
				Pending:          ToolWork{},
				CompactRequested: true,
			},
			want: TurnDecision{
				Action:            TurnActionRunTool,
				NextPhase:         TurnPhasePending,
				NextTaskKind:      TurnTaskTool,
				CompactAfterTools: true,
			},
		},
		{
			name: "turn continuation beats post-model compaction",
			state: TurnState{
				Phase:           TurnPhaseRunning,
				CanAutoCompact:  true,
				CanContinueTurn: true,
			},
			event: ModelOutcomeEvent{
				Outcome:             ModelOutcomeEnd,
				HasContinueMessages: true,
				CompactRequested:    true,
			},
			want: TurnDecision{
				Action:       TurnActionContinueTurn,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskContinue,
			},
		},
		{
			name: "compaction runs when continuation budget exhausted",
			state: TurnState{
				Phase:           TurnPhaseRunning,
				CanAutoCompact:  true,
				CanContinueTurn: false,
			},
			event: ModelOutcomeEvent{
				Outcome:             ModelOutcomeEnd,
				HasContinueMessages: true,
				CompactRequested:    true,
			},
			want: TurnDecision{
				Action:          TurnActionStartCompaction,
				NextPhase:       TurnPhasePending,
				NextTaskKind:    TurnTaskCompaction,
				CompactContinue: false,
			},
		},
		{
			name: "child natural end completes subagent",
			state: TurnState{
				Phase:   TurnPhaseRunning,
				IsChild: true,
			},
			event: ModelOutcomeEvent{
				Outcome: ModelOutcomeEnd,
			},
			want: TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseCompleted,
			},
		},
		{
			name: "root natural end completes turn",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ModelOutcomeEvent{
				Outcome: ModelOutcomeEnd,
			},
			want: TurnDecision{
				Action:     TurnActionCompleteTurn,
				NextPhase:  TurnPhaseCompleted,
				StopReason: "end_turn",
			},
		},
		{
			name: "root rejected settles failed history and completes",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ModelOutcomeEvent{
				Outcome: ModelOutcomeRejected,
			},
			want: TurnDecision{
				Action:              TurnActionCompleteTurn,
				NextPhase:           TurnPhaseCompleted,
				StopReason:          "end_turn",
				SettleFailedHistory: true,
			},
		},
		{
			name: "child rejected completes subagent",
			state: TurnState{
				Phase:   TurnPhaseRunning,
				IsChild: true,
			},
			event: ModelOutcomeEvent{
				Outcome: ModelOutcomeRejected,
			},
			want: TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseCompleted,
			},
		},
		{
			name: "retryable error below cap retries",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ModelOutcomeEvent{
				Outcome:     ModelOutcomeRetryableError,
				Attempts:    2,
				MaxAttempts: 3,
			},
			want: TurnDecision{
				Action:    TurnActionRetryTurn,
				NextPhase: TurnPhasePending,
			},
		},
		{
			name: "retryable error at cap fails root turn",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ModelOutcomeEvent{
				Outcome:     ModelOutcomeRetryableError,
				Attempts:    3,
				MaxAttempts: 3,
			},
			want: TurnDecision{
				Action:              TurnActionFailTurn,
				NextPhase:           TurnPhaseFailed,
				StopReason:          "retries_exhausted",
				SettleFailedHistory: true,
			},
		},
		{
			name: "terminal error fails child subagent",
			state: TurnState{
				Phase:   TurnPhaseRunning,
				IsChild: true,
			},
			event: ModelOutcomeEvent{
				Outcome:     ModelOutcomeTerminalError,
				Attempts:    1,
				MaxAttempts: 3,
			},
			want: TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseFailed,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Reduce(tt.state, tt.event)
			if !errors.Is(err, tt.wantError) {
				t.Fatalf("Reduce() error = %v, want %v", err, tt.wantError)
			}
			if got != tt.want {
				t.Fatalf("Reduce() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReduceToolBatch(t *testing.T) {
	tests := []struct {
		name  string
		state TurnState
		event ToolBatchEvent
		want  TurnDecision
	}{
		{
			name: "sync complete advances to next sync tool",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerSyncComplete,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true},
					{ID: "t2"},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:       TurnActionRunTool,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskTool,
				NextToolID:   "t2",
			},
		},
		{
			name: "sync complete compacts before model when flagged",
			state: TurnState{
				Phase:             TurnPhaseRunning,
				CompactAfterTools: true,
				CanAutoCompact:    true,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerSyncComplete,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:            TurnActionStartCompaction,
				NextPhase:         TurnPhasePending,
				NextTaskKind:      TurnTaskCompaction,
				NextToolID:        "t1",
				Advance:           AdvanceNone,
				CompactContinue:   true,
				AppendToolResults: true,
			},
		},
		{
			name: "park async switches to sync tool when one is ready",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskTool,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerParkAsync,
				Items: []ToolBatchItem{
					{ID: "t1", AsyncExecute: true},
					{ID: "t2", Denied: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:       TurnActionRunTool,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskTool,
				NextToolID:   "t2",
			},
		},
		{
			name: "park async parks when only async tool remains",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskTool,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerParkAsync,
				Items: []ToolBatchItem{
					{ID: "t1", AsyncExecute: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:     TurnActionParkTool,
				NextPhase:  TurnPhaseWaitingTool,
				NextToolID: "t1",
			},
		},
		{
			name: "async event wakes waiting turn when next tool is sync",
			state: TurnState{
				Phase: TurnPhaseWaitingTool,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerAsyncEvent,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true, AsyncExecute: true},
					{ID: "t2"},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:       TurnActionResumeTool,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskTool,
				NextToolID:   "t2",
				Advance:      AdvanceWithWake,
			},
		},
		{
			name: "async event parks waiting subagent from running",
			state: TurnState{
				Phase: TurnPhaseRunning,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerAsyncEvent,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true},
					{ID: "sub1", WaitingSubagent: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:       TurnActionWaitSubagent,
				NextPhase:    TurnPhaseWaitingSubagent,
				NextTaskKind: TurnTaskSubagent,
				NextToolID:   "sub1",
				BatchReady:   true,
			},
		},
		{
			name: "async event advances running batch in place to compaction",
			state: TurnState{
				Phase:             TurnPhaseRunning,
				CompactAfterTools: true,
				CanAutoCompact:    true,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerAsyncEvent,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:            TurnActionStartCompaction,
				NextPhase:         TurnPhasePending,
				NextTaskKind:      TurnTaskCompaction,
				NextToolID:        "t1",
				Advance:           AdvanceInPlace,
				CompactContinue:   true,
				AppendToolResults: true,
				BatchReady:        true,
			},
		},
		{
			name: "choice resolved compacts when all tools denied and settled",
			state: TurnState{
				Phase:             TurnPhaseWaitingChoice,
				CompactAfterTools: true,
				CanAutoCompact:    true,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerChoiceResolved,
				Items: []ToolBatchItem{
					{ID: "t1", Completed: true},
				},
				FallbackToolID: "t1",
			},
			want: TurnDecision{
				Action:            TurnActionStartCompaction,
				NextPhase:         TurnPhasePending,
				NextTaskKind:      TurnTaskCompaction,
				NextToolID:        "t1",
				Advance:           AdvanceWithWake,
				CompactContinue:   true,
				AppendToolResults: true,
			},
		},
		{
			name: "subagent settled wakes waiting parent to model",
			state: TurnState{
				Phase: TurnPhaseWaitingSubagent,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerSubagentSettled,
				Items: []ToolBatchItem{
					{ID: "sub1", Completed: true, WaitingSubagent: true},
				},
				FallbackToolID: "sub1",
			},
			want: TurnDecision{
				Action:       TurnActionRunModel,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskModel,
				NextToolID:   "sub1",
				Advance:      AdvanceWithWake,
			},
		},
		{
			name: "subagent settled noops while sibling tool remains incomplete",
			state: TurnState{
				Phase: TurnPhaseWaitingSubagent,
			},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerSubagentSettled,
				Items: []ToolBatchItem{
					{ID: "sub1", Completed: true, WaitingSubagent: true},
					{ID: "sub2", WaitingSubagent: true},
				},
				FallbackToolID: "sub1",
			},
			want: TurnDecision{
				Action: TurnActionNoop,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Reduce(tt.state, tt.event)
			if err != nil {
				t.Fatalf("Reduce() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("Reduce() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReduceCompactionOutcome(t *testing.T) {
	tests := []struct {
		name  string
		state TurnState
		event CompactionOutcomeEvent
		want  TurnDecision
	}{
		{
			name: "failed below retry cap retries",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskCompaction,
			},
			event: CompactionOutcomeEvent{
				Succeeded:   false,
				Attempts:    1,
				MaxAttempts: 3,
			},
			want: TurnDecision{
				Action:    TurnActionRetryTurn,
				NextPhase: TurnPhasePending,
			},
		},
		{
			name: "failed at cap completes child as failed",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskCompaction,
				IsChild:  true,
			},
			event: CompactionOutcomeEvent{
				Succeeded:   false,
				Attempts:    3,
				MaxAttempts: 3,
			},
			want: TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseFailed,
			},
		},
		{
			name: "succeeded with compact continue advances to model",
			state: TurnState{
				Phase:           TurnPhaseRunning,
				TaskKind:        TurnTaskCompaction,
				CompactContinue: true,
			},
			event: CompactionOutcomeEvent{
				Succeeded: true,
			},
			want: TurnDecision{
				Action:       TurnActionContinueCompaction,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskCompactionContinue,
			},
		},
		{
			name: "succeeded child without continue reports to parent",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskCompaction,
				IsChild:  true,
			},
			event: CompactionOutcomeEvent{
				Succeeded: true,
			},
			want: TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseCompleted,
			},
		},
		{
			name: "succeeded root without continue completes turn",
			state: TurnState{
				Phase:    TurnPhaseRunning,
				TaskKind: TurnTaskCompaction,
			},
			event: CompactionOutcomeEvent{
				Succeeded: true,
			},
			want: TurnDecision{
				Action:     TurnActionCompleteTurn,
				NextPhase:  TurnPhaseCompleted,
				StopReason: "end_turn",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Reduce(tt.state, tt.event)
			if err != nil {
				t.Fatalf("Reduce() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("Reduce() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReduceTurnInterrupt(t *testing.T) {
	tests := []struct {
		name  string
		state TurnState
		event TurnInterruptEvent
		want  TurnDecision
	}{
		{
			name: "active root interrupts active turn",
			state: TurnState{
				Active: true,
				Phase:  TurnPhaseRunning,
			},
			event: TurnInterruptEvent{},
			want: TurnDecision{
				Action:     TurnActionInterruptActive,
				NextPhase:  TurnPhaseInterrupted,
				StopReason: "interrupted",
			},
		},
		{
			name: "inactive root cancels queued turn",
			state: TurnState{
				Active: false,
			},
			event: TurnInterruptEvent{},
			want: TurnDecision{
				Action:     TurnActionCancelQueued,
				NextPhase:  TurnPhaseInterrupted,
				StopReason: "interrupted",
			},
		},
		{
			name: "active child waiting choice settles waiting parent instead of waking",
			state: TurnState{
				Active:  true,
				IsChild: true,
				Phase:   TurnPhaseWaitingChoice,
			},
			event: TurnInterruptEvent{WakeParent: true},
			want: TurnDecision{
				Action:              TurnActionInterruptActive,
				NextPhase:           TurnPhaseInterrupted,
				StopReason:          "interrupted",
				WakeParent:          false,
				SettleWaitingParent: true,
			},
		},
		{
			name: "active running child wakes parent",
			state: TurnState{
				Active:  true,
				IsChild: true,
				Phase:   TurnPhaseRunning,
			},
			event: TurnInterruptEvent{WakeParent: true},
			want: TurnDecision{
				Action:              TurnActionInterruptActive,
				NextPhase:           TurnPhaseInterrupted,
				StopReason:          "interrupted",
				WakeParent:          true,
				SettleWaitingParent: false,
			},
		},
		{
			name: "queued child cancels and preserves wakeParent",
			state: TurnState{
				Active:  false,
				IsChild: true,
			},
			event: TurnInterruptEvent{WakeParent: true},
			want: TurnDecision{
				Action:     TurnActionCancelQueued,
				NextPhase:  TurnPhaseInterrupted,
				StopReason: "interrupted",
				WakeParent: true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Reduce(tt.state, tt.event)
			if err != nil {
				t.Fatalf("Reduce() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("Reduce() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReduceTerminalPhaseLateEvents(t *testing.T) {
	terminalPhases := []TurnPhase{TurnPhaseCompleted, TurnPhaseFailed, TurnPhaseInterrupted}
	for _, phase := range terminalPhases {
		state := TurnState{Phase: phase}
		if _, err := Reduce(state, ModelOutcomeEvent{Outcome: ModelOutcomeEnd}); !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("phase %q model end: expected ErrUnexpectedEvent, got %v", phase, err)
		}
		if _, err := Reduce(state, CompactionOutcomeEvent{Succeeded: true}); !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("phase %q compaction end: expected ErrUnexpectedEvent, got %v", phase, err)
		}
		if _, err := Reduce(state, ToolBatchEvent{
			Trigger:        ToolBatchTriggerAsyncEvent,
			Items:          []ToolBatchItem{{ID: "t1", Completed: true}},
			FallbackToolID: "t1",
		}); !errors.Is(err, ErrUnexpectedEvent) {
			t.Fatalf("phase %q async tool event: expected ErrUnexpectedEvent, got %v", phase, err)
		}
		got, err := Reduce(state, ToolBatchEvent{
			Trigger:        ToolBatchTriggerSubagentSettled,
			Items:          []ToolBatchItem{{ID: "sub1", Completed: true, WaitingSubagent: true}},
			FallbackToolID: "sub1",
		})
		if err != nil {
			t.Fatalf("phase %q late subagent settled: unexpected error %v", phase, err)
		}
		if got.Action != TurnActionNoop {
			t.Fatalf("phase %q late subagent settled: got action %v, want noop", phase, got.Action)
		}
	}
}

func TestReduceUnexpectedTaskKind(t *testing.T) {
	if _, err := Reduce(
		TurnState{Phase: TurnPhaseRunning, TaskKind: TurnTaskCompaction},
		ModelOutcomeEvent{Outcome: ModelOutcomeEnd},
	); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("model outcome during compaction task: expected ErrUnexpectedEvent, got %v", err)
	}
	if _, err := Reduce(
		TurnState{Phase: TurnPhaseRunning, TaskKind: TurnTaskModel},
		CompactionOutcomeEvent{Succeeded: true},
	); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("compaction outcome during model task: expected ErrUnexpectedEvent, got %v", err)
	}
	if _, err := Reduce(
		TurnState{Phase: TurnPhaseRunning, TaskKind: TurnTaskModel},
		ToolBatchEvent{Trigger: ToolBatchTriggerParkAsync, FallbackToolID: "t1"},
	); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("park async during model task: expected ErrUnexpectedEvent, got %v", err)
	}
}

func TestReduceDuplicateToolSettlement(t *testing.T) {
	got, err := Reduce(
		TurnState{Phase: TurnPhaseWaitingTool},
		ToolBatchEvent{
			Trigger: ToolBatchTriggerAsyncEvent,
			Items: []ToolBatchItem{
				{ID: "t1", Completed: true, AsyncExecute: true},
				{ID: "t2", AsyncExecute: true},
			},
			FallbackToolID: "t1",
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Action != TurnActionNoop {
		t.Fatalf("expected noop while another async tool is still pending, got %+v", got)
	}

	got, err = Reduce(
		TurnState{Phase: TurnPhaseWaitingSubagent},
		ToolBatchEvent{
			Trigger: ToolBatchTriggerAsyncEvent,
			Items: []ToolBatchItem{
				{ID: "t1", Completed: true, AsyncExecute: true},
				{ID: "sub1", WaitingSubagent: true},
			},
			FallbackToolID: "t1",
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Action != TurnActionNoop {
		t.Fatalf("expected noop when already waiting_subagent, got %+v", got)
	}
}

func TestReduceWaitingBudgetInterrupt(t *testing.T) {
	got, err := Reduce(
		TurnState{Active: true, Phase: TurnPhaseWaitingBudget},
		TurnInterruptEvent{},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := TurnDecision{
		Action:     TurnActionInterruptActive,
		NextPhase:  TurnPhaseInterrupted,
		StopReason: "interrupted",
	}
	if got != want {
		t.Fatalf("Reduce() = %+v, want %+v", got, want)
	}
	if _, err := Reduce(
		TurnState{Active: true, Phase: TurnPhaseWaitingBudget},
		ModelOutcomeEvent{Outcome: ModelOutcomeEnd},
	); !errors.Is(err, ErrUnexpectedEvent) {
		t.Fatalf("model end during waiting_budget: expected ErrUnexpectedEvent, got %v", err)
	}
}

func TestReduceInvalidStateEventCombination(t *testing.T) {
	tests := []struct {
		name  string
		state TurnState
		event TurnEvent
	}{
		{
			name:  "sync complete while waiting choice",
			state: TurnState{Phase: TurnPhaseWaitingChoice},
			event: ToolBatchEvent{
				Trigger:        ToolBatchTriggerSyncComplete,
				Items:          []ToolBatchItem{{ID: "t1", Completed: true}},
				FallbackToolID: "t1",
			},
		},
		{
			name:  "choice resolved while running",
			state: TurnState{Phase: TurnPhaseRunning},
			event: ToolBatchEvent{
				Trigger:        ToolBatchTriggerChoiceResolved,
				Items:          []ToolBatchItem{{ID: "t1", Completed: true}},
				FallbackToolID: "t1",
			},
		},
		{
			name:  "choice resolved with waiting subagent item is unreachable",
			state: TurnState{Phase: TurnPhaseWaitingChoice},
			event: ToolBatchEvent{
				Trigger: ToolBatchTriggerChoiceResolved,
				Items: []ToolBatchItem{
					{ID: "sub1", WaitingSubagent: true},
				},
				FallbackToolID: "sub1",
			},
		},
		{
			name:  "subagent settled with empty phase",
			state: TurnState{Phase: TurnPhaseNone},
			event: ToolBatchEvent{
				Trigger:        ToolBatchTriggerSubagentSettled,
				Items:          []ToolBatchItem{{ID: "sub1", Completed: true}},
				FallbackToolID: "sub1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Reduce(tt.state, tt.event); !errors.Is(err, ErrUnexpectedEvent) {
				t.Fatalf("expected ErrUnexpectedEvent, got %v", err)
			}
		})
	}
}
