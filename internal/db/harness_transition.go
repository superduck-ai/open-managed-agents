package db

import (
	"context"
	"errors"

	"github.com/google/uuid"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/yourbatis"
)

func (r harnessTurnRow) turnState(found bool) harness.TurnState {
	if !found {
		return harness.TurnState{}
	}
	return harness.TurnState{
		Phase:             harness.TurnPhase(r.State),
		TaskKind:          harness.TurnTaskKind(r.TaskKind),
		Active:            r.active(),
		IsChild:           r.isChild(),
		CompactAfterTools: r.CompactAfterTools,
		CompactContinue:   r.CompactContinue,
		CanAutoCompact:    r.canAutoCompact(),
		CanContinueTurn:   r.canContinueTurn(),
	}
}

func harnessToolBatchItems(batch []harnessToolRow) []harness.ToolBatchItem {
	items := make([]harness.ToolBatchItem, len(batch))
	for i := range batch {
		items[i] = harness.ToolBatchItem{
			ID:              batch[i].UUID,
			Completed:       batch[i].Result != nil,
			WaitingSubagent: batch[i].SubagentThreadUUID != nil,
			AsyncExecute:    batch[i].isAsyncExecute(),
			Denied:          batch[i].Decision == "deny",
		}
	}
	return items
}

func harnessModelOutcomeKind(phase HarnessModelPhase) harness.ModelOutcomeKind {
	switch phase {
	case HarnessModelEnd:
		return harness.ModelOutcomeEnd
	case HarnessModelRejected:
		return harness.ModelOutcomeRejected
	case HarnessModelTerminalError, HarnessModelStepFailure:
		return harness.ModelOutcomeTerminalError
	default:
		return harness.ModelOutcomeRetryableError
	}
}

func reduceHarnessTurn(state harness.TurnState, event harness.TurnEvent) (harness.TurnDecision, error) {
	decision, err := harness.Reduce(state, event)
	if errors.Is(err, harness.ErrUnexpectedInput) || errors.Is(err, harness.ErrUnexpectedEvent) {
		return harness.TurnDecision{}, ErrInvalidState
	}
	return decision, err
}

func applyInPlaceToolBatchDecisionTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turnRef HarnessTurnRef, row harnessTurnRow, batch []harnessToolRow, decision harness.TurnDecision) error {
	if decision.AppendToolResults {
		if err := appendToolBatchResultsTx(ctx, executor, row.historyKey(turnRef), row.UUID, batch); err != nil {
			return err
		}
	}
	if decision.Action == harness.TurnActionStartCompaction {
		return requireHarnessLease(mapper.AdvanceRunningCompaction(ctx, harnessResumeWaitingParams{
			Ref: turnRef, FromState: row.State, TaskUUID: uuid.NewString(),
		}))
	}
	return requireHarnessLease(mapper.AdvanceRunningTools(ctx, harnessResumeWaitingParams{
		Ref: turnRef, FromState: row.State, TaskUUID: uuid.NewString(), ToolUUID: decision.NextToolID, Kind: HarnessModelTask,
	}))
}

func applyWaitingToolBatchDecisionTx(ctx context.Context, executor yourbatis.Executor, mapper CloudHarnessMapper, turnRef HarnessTurnRef, row harnessTurnRow, batch []harnessToolRow, decision harness.TurnDecision, resumeKind, taskUUID, inputUUID string) error {
	if decision.AppendToolResults {
		if err := appendToolBatchResultsTx(ctx, executor, row.historyKey(turnRef), row.UUID, batch); err != nil {
			return err
		}
	}
	if decision.Action == harness.TurnActionStartCompaction {
		return requireHarnessLease(mapper.ResumeWaitingCompaction(ctx, harnessResumeWaitingParams{
			Ref: turnRef, FromState: row.State, ResumeKind: resumeKind,
			TaskUUID: taskUUID, InputUUID: inputUUID,
		}))
	}
	return requireHarnessLease(mapper.ResumeWaitingTools(ctx, harnessResumeWaitingParams{
		Ref: turnRef, FromState: row.State, ResumeKind: resumeKind,
		TaskUUID: taskUUID, ToolUUID: decision.NextToolID, Kind: string(decision.NextTaskKind), InputUUID: inputUUID,
	}))
}
