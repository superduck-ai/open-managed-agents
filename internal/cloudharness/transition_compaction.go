package cloudharness

type CompactionOutcomeEvent struct {
	Succeeded   bool
	Terminal    bool
	Attempts    int
	MaxAttempts int
}

func (CompactionOutcomeEvent) turnEvent() {}

func reduceCompactionOutcome(state TurnState, event CompactionOutcomeEvent) (TurnDecision, error) {
	if state.Phase != TurnPhaseRunning || state.TaskKind != TurnTaskCompaction {
		return TurnDecision{}, ErrUnexpectedEvent
	}
	if !event.Succeeded {
		if !event.Terminal && event.Attempts < event.MaxAttempts {
			return TurnDecision{
				Action:    TurnActionRetryTurn,
				NextPhase: TurnPhasePending,
			}, nil
		}
		if state.IsChild {
			return TurnDecision{
				Action:    TurnActionCompleteSubagent,
				NextPhase: TurnPhaseFailed,
			}, nil
		}
		return TurnDecision{
			Action:     TurnActionFailTurn,
			NextPhase:  TurnPhaseFailed,
			StopReason: "retries_exhausted",
		}, nil
	}
	if state.CompactContinue {
		return TurnDecision{
			Action:       TurnActionContinueCompaction,
			NextPhase:    TurnPhasePending,
			NextTaskKind: TurnTaskCompactionContinue,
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
