package cloudharness

import "errors"

var ErrUnexpectedEvent = errors.New("unexpected turn event")

type TurnPhase string

const (
	TurnPhaseNone            TurnPhase = ""
	TurnPhasePending         TurnPhase = "pending"
	TurnPhaseRunning         TurnPhase = "running"
	TurnPhaseWaitingChoice   TurnPhase = "waiting_choice"
	TurnPhaseWaitingTool     TurnPhase = "waiting_tool"
	TurnPhaseWaitingSubagent TurnPhase = "waiting_subagent"
	TurnPhaseWaitingBudget   TurnPhase = "waiting_budget"
	TurnPhaseCompleted       TurnPhase = "completed"
	TurnPhaseFailed          TurnPhase = "failed"
	TurnPhaseInterrupted     TurnPhase = "interrupted"
)

type TurnTaskKind string

const (
	TurnTaskNone               TurnTaskKind = ""
	TurnTaskModel              TurnTaskKind = "model"
	TurnTaskTool               TurnTaskKind = "tool"
	TurnTaskSubagent           TurnTaskKind = "subagent"
	TurnTaskCompaction         TurnTaskKind = "compaction"
	TurnTaskCompactionContinue TurnTaskKind = "compaction_continue"
	TurnTaskContinue           TurnTaskKind = "turn_continue"
)

type AdvanceMode uint8

const (
	AdvanceNone AdvanceMode = iota
	AdvanceInPlace
	AdvanceWithWake
)

type TurnState struct {
	Phase             TurnPhase
	TaskKind          TurnTaskKind
	Active            bool
	IsChild           bool
	CompactAfterTools bool
	CompactContinue   bool
	CanAutoCompact    bool
	CanContinueTurn   bool
}

type TurnEvent interface {
	turnEvent()
}

type TurnAction uint8

const (
	TurnActionNoop TurnAction = iota
	TurnActionParkChoice
	TurnActionRunTool
	TurnActionResumeTool
	TurnActionParkTool
	TurnActionWaitSubagent
	TurnActionRunModel
	TurnActionContinueTurn
	TurnActionStartCompaction
	TurnActionContinueCompaction
	TurnActionCompleteSubagent
	TurnActionCompleteTurn
	TurnActionFailTurn
	TurnActionRetryTurn
	TurnActionInterruptActive
	TurnActionCancelQueued
)

type TurnDecision struct {
	Action              TurnAction
	NextPhase           TurnPhase
	NextTaskKind        TurnTaskKind
	NextToolID          string
	StopReason          string
	Advance             AdvanceMode
	CompactAfterTools   bool
	CompactContinue     bool
	AppendToolResults   bool
	BatchReady          bool
	SettleFailedHistory bool
	WakeParent          bool
	SettleWaitingParent bool
}

func Reduce(state TurnState, event TurnEvent) (TurnDecision, error) {
	switch e := event.(type) {
	case ModelOutcomeEvent:
		return reduceModelOutcome(state, e)
	case ToolBatchEvent:
		return reduceToolBatch(state, e)
	case CompactionOutcomeEvent:
		return reduceCompactionOutcome(state, e)
	case TurnInterruptEvent:
		return reduceTurnInterrupt(state, e)
	default:
		return TurnDecision{}, ErrUnexpectedEvent
	}
}
