package cloudharness

type TurnInterruptEvent struct {
	WakeParent bool
}

func (TurnInterruptEvent) turnEvent() {}

func reduceTurnInterrupt(state TurnState, event TurnInterruptEvent) (TurnDecision, error) {
	if state.Active {
		wakeParent := state.IsChild && event.WakeParent && state.Phase != TurnPhaseWaitingChoice
		settleWaitingParent := state.IsChild && event.WakeParent && state.Phase == TurnPhaseWaitingChoice
		return TurnDecision{
			Action:              TurnActionInterruptActive,
			NextPhase:           TurnPhaseInterrupted,
			StopReason:          "interrupted",
			WakeParent:          wakeParent,
			SettleWaitingParent: settleWaitingParent,
		}, nil
	}
	return TurnDecision{
		Action:     TurnActionCancelQueued,
		NextPhase:  TurnPhaseInterrupted,
		StopReason: "interrupted",
		WakeParent: state.IsChild && event.WakeParent,
	}, nil
}
