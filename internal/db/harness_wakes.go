package db

import (
	"cmp"
	"context"
	"slices"

	"github.com/google/uuid"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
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

func scheduleHarnessRecovery(ctx context.Context, mapper CloudHarnessMapper, row harnessExpiredRunningRow) (string, int64, error) {
	inputUUID := uuid.NewString()
	affected, err := mapper.ScheduleTurnRecovery(ctx, harnessRecoveryScheduleParams{
		SessionUUID: row.SessionUUID, ThreadUUID: row.ThreadUUID, TurnUUID: row.TurnUUID, InputUUID: inputUUID,
	})
	return inputUUID, affected, err
}

func (d *DB) RecoverExpiredHarnessTurns(ctx context.Context, limit int) (int, error) {
	recovered, _, err := d.RecoverExpiredHarnessTurnsWithEvents(ctx, limit)
	return recovered, err
}

func (d *DB) RecoverExpiredHarnessTurnsWithEvents(ctx context.Context, limit int) (int, []HarnessRecoveredSessionEvents, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := NewCloudHarnessMapper(d.mapperDB).ListExpiredRunningTurns(ctx, limit)
	if err != nil || len(rows) == 0 {
		return 0, nil, err
	}
	slices.SortFunc(rows, func(a, b harnessExpiredRunningRow) int {
		if c := cmp.Compare(a.SessionUUID, b.SessionUUID); c != 0 {
			return c
		}
		return cmp.Compare(a.ThreadUUID, b.ThreadUUID)
	})
	recovered := 0
	var out []HarnessRecoveredSessionEvents
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sessionMapper := NewSessionMapper(executor)
		codeMapper := NewCodeSessionMapper(executor)
		harnessMapper := NewCloudHarnessMapper(executor)
		lockedSessions := make(map[string]Session)
		skippedSessions := make(map[string]bool)
		eventsBySession := make(map[string]*HarnessRecoveredSessionEvents)
		for _, row := range rows {
			if skippedSessions[row.SessionUUID] {
				continue
			}
			session, ok := lockedSessions[row.SessionUUID]
			if !ok {
				sRow, found, err := sessionMapper.LockForRecovery(ctx, row.WorkspaceUUID, row.SessionUUID)
				if err != nil {
					return err
				}
				if !found {
					skippedSessions[row.SessionUUID] = true
					continue
				}
				session = sRow.session()
				if _, _, err := codeMapper.LockLatestInputState(ctx, session.WorkspaceUUID, session.UUID); err != nil {
					return err
				}
				lockedSessions[row.SessionUUID] = session
			}
			inputUUID, affected, err := scheduleHarnessRecovery(ctx, harnessMapper, row)
			if err != nil {
				return err
			}
			if affected == 0 {
				continue
			}
			recovered++
			events, err := emitHarnessThreadStatusTx(ctx, executor, session, row.ThreadUUID, "session.thread_status_rescheduled", "rescheduled:"+row.TurnUUID+":"+inputUUID)
			if err != nil {
				return err
			}
			if len(events) == 0 {
				continue
			}
			for _, ev := range events {
				if status, ok := maevents.SessionStatus(ev.EventType); ok {
					session.Status = status
				}
			}
			lockedSessions[row.SessionUUID] = session
			bucket := eventsBySession[row.SessionUUID]
			if bucket == nil {
				out = append(out, HarnessRecoveredSessionEvents{
					WorkspaceUUID:     session.WorkspaceUUID,
					SessionExternalID: session.ExternalID,
				})
				bucket = &out[len(out)-1]
				eventsBySession[row.SessionUUID] = bucket
			}
			bucket.Events = append(bucket.Events, events...)
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return recovered, out, nil
}
