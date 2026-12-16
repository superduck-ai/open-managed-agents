package db

import (
	"context"

	"github.com/google/uuid"
	"github.com/superduck-ai/yourbatis"
)

const (
	HarnessChoiceResponse = "choice_response"
	HarnessToolResult     = "tool_result"
	HarnessSubagentResult = "subagent_result"
	HarnessBudgetResumed  = "budget_resumed"
	HarnessTurnRecovery   = "turn_recovery"
)

type HarnessWake struct {
	Turn      HarnessTurnRef
	InputUUID string
	Kind      string
}

func (d *DB) HarnessResumeWork(ctx context.Context, ref HarnessTurnRef, kind string) (HarnessTask, bool, error) {
	ref = ref.normalized()
	row, found, err := NewCloudHarnessMapper(d.mapperDB).FindResumeWork(ctx, ref, kind)
	return row.task(ref), found, err
}

func (d *DB) ListReadyHarnessInputs(ctx context.Context, limit int) ([]HarnessWake, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListReadyInputs(ctx, limit)
	if err != nil {
		return nil, err
	}
	inputs := make([]HarnessWake, 0, len(rows))
	for _, row := range rows {
		inputs = append(inputs, HarnessWake{
			Turn: HarnessTurnRef{
				UUID:             row.UUID,
				OrganizationUUID: row.OrganizationUUID,
				WorkspaceUUID:    row.WorkspaceUUID,
				SessionUUID:      row.SessionUUID,
				ThreadUUID:       row.ThreadUUID,
			},
			InputUUID: row.ResumeInputUUID, Kind: row.Kind,
		})
	}
	return inputs, nil
}

func (d *DB) MarkHarnessInputPublished(ctx context.Context, input HarnessWake) error {
	return NewCloudHarnessMapper(d.mapperDB).MarkInputPublished(ctx, input.Turn.normalized(), input.InputUUID)
}

func (d *DB) RecoverExpiredHarnessTurns(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 64
	}
	recovered := 0
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewCloudHarnessMapper(executor)
		rows, err := mapper.LockExpiredRunningTurns(ctx, limit)
		if err != nil {
			return err
		}
		for _, row := range rows {
			affected, err := mapper.ScheduleTurnRecovery(ctx, harnessRecoveryScheduleParams{
				SessionUUID: row.SessionUUID,
				ThreadUUID:  row.ThreadUUID,
				TurnUUID:    row.TurnUUID,
				InputUUID:   uuid.NewString(),
			})
			if err != nil {
				return err
			}
			if affected > 0 {
				recovered++
			}
		}
		return nil
	})
	return recovered, err
}
