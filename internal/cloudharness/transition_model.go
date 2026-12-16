package cloudharness

type ModelOutcomeKind uint8

const (
	ModelOutcomeEnd ModelOutcomeKind = iota + 1
	ModelOutcomeRejected
	ModelOutcomeTerminalError
	ModelOutcomeRetryableError
)

type ModelOutcomeEvent struct {
	Outcome             ModelOutcomeKind
	Pending             Work
	HasContinueMessages bool
	CompactRequested    bool
	Attempts            int
	MaxAttempts         int
}

func (ModelOutcomeEvent) turnEvent() {}

func reduceModelOutcome(state TurnState, event ModelOutcomeEvent) (TurnDecision, error) {
	if state.Phase != TurnPhaseRunning ||
		state.TaskKind == TurnTaskCompaction ||
		state.TaskKind == TurnTaskTool ||
		state.TaskKind == TurnTaskSubagent {
		return TurnDecision{}, ErrUnexpectedEvent
	}
	switch event.Outcome {
	case ModelOutcomeEnd:
		return reduceModelEnd(state, event)
	case ModelOutcomeRejected:
		if state.IsChild {
			return TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseCompleted,
			}, nil
		}
		return TurnDecision{
			Action:              TurnActionCompleteTurn,
			NextPhase:           TurnPhaseCompleted,
			StopReason:          "end_turn",
			SettleFailedHistory: true,
		}, nil
	case ModelOutcomeTerminalError:
		return reduceModelExhausted(state), nil
	case ModelOutcomeRetryableError:
		if event.Attempts >= event.MaxAttempts {
			return reduceModelExhausted(state), nil
		}
		return TurnDecision{
			Action:    TurnActionRetryTurn,
			NextPhase: TurnPhasePending,
		}, nil
	default:
		return TurnDecision{}, ErrUnexpectedEvent
	}
}

func reduceModelEnd(state TurnState, event ModelOutcomeEvent) (TurnDecision, error) {
	shouldCompact := event.CompactRequested && state.CanAutoCompact
	switch event.Pending.(type) {
	case UserChoiceWork:
		if state.IsChild {
			return TurnDecision{}, ErrUnexpectedInput
		}
		return TurnDecision{
			Action:            TurnActionParkChoice,
			NextPhase:         TurnPhaseWaitingChoice,
			CompactAfterTools: shouldCompact,
		}, nil
	case ApprovalWork:
		return TurnDecision{
			Action:            TurnActionParkChoice,
			NextPhase:         TurnPhaseWaitingChoice,
			CompactAfterTools: shouldCompact,
		}, nil
	case ToolWork:
		return TurnDecision{
			Action:            TurnActionRunTool,
			NextPhase:         TurnPhasePending,
			NextTaskKind:      TurnTaskTool,
			CompactAfterTools: shouldCompact,
		}, nil
	}
	if event.HasContinueMessages && state.CanContinueTurn {
		return TurnDecision{
			Action:       TurnActionContinueTurn,
			NextPhase:    TurnPhasePending,
			NextTaskKind: TurnTaskContinue,
		}, nil
	}
	if shouldCompact {
		return TurnDecision{
			Action:          TurnActionStartCompaction,
			NextPhase:       TurnPhasePending,
			NextTaskKind:    TurnTaskCompaction,
			CompactContinue: false,
		}, nil
	}
	if state.IsChild {
		return TurnDecision{
			Action:    TurnActionCompleteSubagent,
			NextPhase: TurnPhaseCompleted,
		}, nil
	}
	return TurnDecision{
		Action:     TurnActionCompleteTurn,
		NextPhase:  TurnPhaseCompleted,
		StopReason: "end_turn",
	}, nil
}

func reduceModelExhausted(state TurnState) TurnDecision {
	if state.IsChild {
		return TurnDecision{
			Action:    TurnActionCompleteSubagent,
			NextPhase: TurnPhaseFailed,
		}
	}
	return TurnDecision{
		Action:              TurnActionFailTurn,
		NextPhase:           TurnPhaseFailed,
		StopReason:          "retries_exhausted",
		SettleFailedHistory: true,
	}
}
