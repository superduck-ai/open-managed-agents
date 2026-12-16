package cloudharness

type ToolBatchTrigger uint8

const (
	ToolBatchTriggerSyncComplete ToolBatchTrigger = iota + 1
	ToolBatchTriggerParkAsync
	ToolBatchTriggerAsyncEvent
	ToolBatchTriggerChoiceResolved
	ToolBatchTriggerSubagentSettled
)

type ToolBatchItem struct {
	ID              string
	Completed       bool
	WaitingSubagent bool
	AsyncExecute    bool
	Denied          bool
}

type ToolBatchEvent struct {
	Trigger        ToolBatchTrigger
	Items          []ToolBatchItem
	FallbackToolID string
}

func (ToolBatchEvent) turnEvent() {}

type toolBatchNextKind uint8

const (
	toolBatchNextTool toolBatchNextKind = iota + 1
	toolBatchNextSubagent
	toolBatchNextModel
)

func selectNextToolBatchItem(items []ToolBatchItem) (string, bool, toolBatchNextKind) {
	var asyncToolID string
	var waitingSubagentID string
	for _, item := range items {
		if item.Completed {
			continue
		}
		if item.WaitingSubagent {
			if waitingSubagentID == "" {
				waitingSubagentID = item.ID
			}
			continue
		}
		if !item.AsyncExecute {
			if item.Denied || asyncToolID == "" {
				return item.ID, false, toolBatchNextTool
			}
			return asyncToolID, true, toolBatchNextTool
		}
		if asyncToolID == "" {
			asyncToolID = item.ID
		}
	}
	if asyncToolID != "" {
		return asyncToolID, true, toolBatchNextTool
	}
	if waitingSubagentID != "" {
		return waitingSubagentID, false, toolBatchNextSubagent
	}
	return "", false, toolBatchNextModel
}

func hasIncompleteToolBatchItem(items []ToolBatchItem) bool {
	for _, item := range items {
		if !item.Completed {
			return true
		}
	}
	return false
}

func reduceToolBatch(state TurnState, event ToolBatchEvent) (TurnDecision, error) {
	switch event.Trigger {
	case ToolBatchTriggerSyncComplete:
		if state.Phase != TurnPhaseRunning || (state.TaskKind != TurnTaskNone && state.TaskKind != TurnTaskTool) {
			return TurnDecision{}, ErrUnexpectedEvent
		}
		return reduceSyncToolBatch(state, event), nil
	case ToolBatchTriggerParkAsync:
		if state.Phase != TurnPhaseRunning || state.TaskKind != TurnTaskTool {
			return TurnDecision{}, ErrUnexpectedEvent
		}
		return reduceParkAsyncToolBatch(state, event), nil
	case ToolBatchTriggerAsyncEvent:
		return reduceAsyncToolBatchEvent(state, event)
	case ToolBatchTriggerChoiceResolved:
		return reduceChoiceResolvedToolBatch(state, event)
	case ToolBatchTriggerSubagentSettled:
		return reduceSubagentSettledToolBatch(state, event)
	default:
		return TurnDecision{}, ErrUnexpectedEvent
	}
}

func reduceSyncToolBatch(state TurnState, event ToolBatchEvent) TurnDecision {
	nextID, _, nextKind := selectNextToolBatchItem(event.Items)
	switch nextKind {
	case toolBatchNextTool:
		return TurnDecision{
			Action:       TurnActionRunTool,
			NextPhase:    TurnPhasePending,
			NextTaskKind: TurnTaskTool,
			NextToolID:   nextID,
		}
	case toolBatchNextSubagent:
		return TurnDecision{
			Action:       TurnActionWaitSubagent,
			NextPhase:    TurnPhaseWaitingSubagent,
			NextTaskKind: TurnTaskSubagent,
			NextToolID:   nextID,
		}
	default:
		return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceNone, false)
	}
}

func reduceParkAsyncToolBatch(state TurnState, event ToolBatchEvent) TurnDecision {
	if len(event.Items) == 0 {
		return TurnDecision{
			Action:     TurnActionParkTool,
			NextPhase:  TurnPhaseWaitingTool,
			NextToolID: event.FallbackToolID,
		}
	}
	nextID, nextAsync, nextKind := selectNextToolBatchItem(event.Items)
	if nextKind != toolBatchNextTool {
		return reduceSyncToolBatch(state, event)
	}
	if !nextAsync {
		return TurnDecision{
			Action:       TurnActionRunTool,
			NextPhase:    TurnPhasePending,
			NextTaskKind: TurnTaskTool,
			NextToolID:   nextID,
		}
	}
	return TurnDecision{
		Action:     TurnActionParkTool,
		NextPhase:  TurnPhaseWaitingTool,
		NextToolID: nextID,
	}
}

func reduceAsyncToolBatchEvent(state TurnState, event ToolBatchEvent) (TurnDecision, error) {
	switch state.Phase {
	case TurnPhaseRunning, TurnPhasePending:
		if state.TaskKind != TurnTaskNone && state.TaskKind != TurnTaskTool {
			return TurnDecision{}, ErrUnexpectedEvent
		}
	case TurnPhaseWaitingTool, TurnPhaseWaitingSubagent:
	default:
		return TurnDecision{}, ErrUnexpectedEvent
	}
	nextID, nextAsync, nextKind := selectNextToolBatchItem(event.Items)
	if nextKind == toolBatchNextTool {
		if state.Phase == TurnPhaseWaitingTool && !nextAsync {
			return TurnDecision{
				Action:       TurnActionResumeTool,
				NextPhase:    TurnPhasePending,
				NextTaskKind: TurnTaskTool,
				NextToolID:   nextID,
				Advance:      AdvanceWithWake,
			}, nil
		}
		return TurnDecision{Action: TurnActionNoop}, nil
	}
	if nextKind == toolBatchNextSubagent {
		if state.Phase == TurnPhaseWaitingSubagent {
			return TurnDecision{Action: TurnActionNoop}, nil
		}
		return TurnDecision{
			Action:       TurnActionWaitSubagent,
			NextPhase:    TurnPhaseWaitingSubagent,
			NextTaskKind: TurnTaskSubagent,
			NextToolID:   nextID,
			BatchReady:   state.Phase == TurnPhaseRunning,
		}, nil
	}
	if state.Phase == TurnPhaseRunning || state.Phase == TurnPhasePending {
		return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceInPlace, state.Phase == TurnPhaseRunning), nil
	}
	return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceWithWake, false), nil
}

func reduceChoiceResolvedToolBatch(state TurnState, event ToolBatchEvent) (TurnDecision, error) {
	if state.Phase != TurnPhaseWaitingChoice {
		return TurnDecision{}, ErrUnexpectedEvent
	}
	nextID, _, nextKind := selectNextToolBatchItem(event.Items)
	switch nextKind {
	case toolBatchNextTool:
		return TurnDecision{
			Action:       TurnActionResumeTool,
			NextPhase:    TurnPhasePending,
			NextTaskKind: TurnTaskTool,
			NextToolID:   nextID,
			Advance:      AdvanceWithWake,
		}, nil
	case toolBatchNextSubagent:
		return TurnDecision{}, ErrUnexpectedEvent
	default:
		return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceWithWake, false), nil
	}
}

func reduceSubagentSettledToolBatch(state TurnState, event ToolBatchEvent) (TurnDecision, error) {
	if state.Phase == TurnPhaseNone {
		return TurnDecision{}, ErrUnexpectedEvent
	}
	if hasIncompleteToolBatchItem(event.Items) {
		return TurnDecision{Action: TurnActionNoop}, nil
	}
	switch state.Phase {
	case TurnPhaseWaitingSubagent, TurnPhaseWaitingTool:
		return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceWithWake, false), nil
	case TurnPhaseRunning, TurnPhasePending:
		if state.TaskKind == TurnTaskTool {
			return resolveToolBatchCompletion(state, event.FallbackToolID, AdvanceInPlace, false), nil
		}
		return TurnDecision{Action: TurnActionNoop}, nil
	default:
		return TurnDecision{Action: TurnActionNoop}, nil
	}
}

func resolveToolBatchCompletion(state TurnState, fallbackToolID string, advance AdvanceMode, batchReady bool) TurnDecision {
	if state.CompactAfterTools && state.CanAutoCompact {
		return TurnDecision{
			Action:            TurnActionStartCompaction,
			NextPhase:         TurnPhasePending,
			NextTaskKind:      TurnTaskCompaction,
			NextToolID:        fallbackToolID,
			Advance:           advance,
			CompactContinue:   true,
			AppendToolResults: true,
			BatchReady:        batchReady,
		}
	}
	return TurnDecision{
		Action:       TurnActionRunModel,
		NextPhase:    TurnPhasePending,
		NextTaskKind: TurnTaskModel,
		NextToolID:   fallbackToolID,
		Advance:      advance,
		BatchReady:   batchReady,
	}
}
