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

type HarnessDispatchScan struct {
	after   int64
	through *int64
}

func (scan HarnessDispatchScan) More() bool { return scan.through != nil }

func (scan *HarnessDispatchScan) advance(position, ceiling int64, full bool) {
	*scan = HarnessDispatchScan{}
	if full && position < ceiling {
		scan.after = position
		scan.through = &ceiling
	}
}

func (d *DB) ListReadyHarnessInputs(ctx context.Context, limit int) ([]HarnessWake, error) {
	return d.NextReadyHarnessInputs(ctx, limit, &HarnessDispatchScan{})
}

func (d *DB) ListSessionReadyHarnessInputs(ctx context.Context, scope HarnessTurnRef, limit int) ([]HarnessWake, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListReadyInputs(ctx, 0, nil, &scope, limit)
	if err != nil {
		return nil, err
	}
	return decodeHarnessWakes(rows), nil
}

func (d *DB) NextReadyHarnessInputs(ctx context.Context, limit int, scan *HarnessDispatchScan) ([]HarnessWake, error) {
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListReadyInputs(ctx, scan.after, scan.through, nil, limit)
	if err != nil {
		return nil, err
	}
	inputs := decodeHarnessWakes(rows)
	if len(rows) == 0 {
		*scan = HarnessDispatchScan{}
	} else {
		last := rows[len(rows)-1]
		scan.advance(last.Position, last.Ceiling, len(rows) == limit)
	}
	return inputs, nil
}

func decodeHarnessWakes(rows []harnessWakeRow) []HarnessWake {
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
	return inputs
}

func (d *DB) MarkHarnessInputPublished(ctx context.Context, input HarnessWake) error {
	return NewCloudHarnessMapper(d.mapperDB).MarkInputPublished(ctx, input.Turn.normalized(), input.InputUUID)
}

func (d *DB) DeferHarnessInputFallback(ctx context.Context, input HarnessWake) error {
	return NewCloudHarnessMapper(d.mapperDB).DeferInputFallback(ctx, input.Turn.normalized(), input.InputUUID)
}

func scheduleHarnessRecovery(ctx context.Context, mapper CloudHarnessMapper, row harnessExpiredRunningRow) (int64, error) {
	return mapper.ScheduleTurnRecovery(ctx, harnessRecoveryScheduleParams{
		SessionUUID: row.SessionUUID, ThreadUUID: row.ThreadUUID, TurnUUID: row.TurnUUID, InputUUID: uuid.NewString(),
	})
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
			affected, err := scheduleHarnessRecovery(ctx, mapper, row)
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
