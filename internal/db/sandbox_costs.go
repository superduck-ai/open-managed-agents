package db

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type SandboxCostSyncState struct {
	LastAsOf       *time.Time
	LastFullSyncAt *time.Time
}

type SandboxCostDay struct {
	SessionUUID string `json:"session_uuid"`
	UsageDate   string `json:"usage_date"`
	Currency    string `json:"currency"`
	Amount      string `json:"amount"`
	Provisional bool   `json:"provisional"`
}

type SandboxCostSnapshot struct {
	Start      time.Time
	AsOf       time.Time
	FullSyncAt *time.Time
	Days       []SandboxCostDay
}

type SandboxCostChanges struct {
	Stale    bool
	Upserted int64
	Deleted  int64
}

type SandboxCost struct {
	Currency    string
	Amount      string
	Provisional bool
	AsOf        time.Time
}

type SandboxCostQuery struct {
	OrganizationUUID string
	WorkspaceUUID    string
	StartingAt       time.Time
	EndingBefore     time.Time
}

type SandboxCostTotal struct {
	Currency    string
	Amount      string
	Provisional bool
}

type SandboxCostReportDay struct {
	Date string
	SandboxCostTotal
}

type SandboxCostReport struct {
	Totals []SandboxCostTotal
	Daily  []SandboxCostReportDay
}

func (d *DB) SandboxCostSyncState(ctx context.Context) (SandboxCostSyncState, error) {
	row, err := NewSandboxCostMapper(d.mapperDB).FindSyncState(ctx)
	return SandboxCostSyncState(row), err
}

func (d *DB) ApplySandboxCostSnapshot(ctx context.Context, snapshot SandboxCostSnapshot) (SandboxCostChanges, error) {
	days := snapshot.Days
	if days == nil {
		days = []SandboxCostDay{}
	}
	encoded, err := json.Marshal(days)
	if err != nil {
		return SandboxCostChanges{}, fmt.Errorf("encode sandbox cost days: %w", err)
	}
	var changes SandboxCostChanges
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxCostMapper(executor)
		state, err := mapper.LockSyncState(ctx)
		if err != nil {
			return fmt.Errorf("lock sandbox cost sync state: %w", err)
		}
		if state.LastAsOf != nil && snapshot.AsOf.Before(*state.LastAsOf) {
			changes.Stale = true
			return nil
		}
		if changes.Deleted, err = mapper.DeleteMissingDays(ctx, snapshot.Start.Format(time.DateOnly), string(encoded)); err != nil {
			return fmt.Errorf("delete missing sandbox cost days: %w", err)
		}
		if changes.Upserted, err = mapper.UpsertDays(ctx, string(encoded)); err != nil {
			return fmt.Errorf("upsert sandbox cost days: %w", err)
		}
		return mapper.UpdateSyncState(ctx, snapshot.AsOf, snapshot.FullSyncAt)
	})
	return changes, err
}

func (d *DB) SessionSandboxCosts(ctx context.Context, organizationUUID, workspaceUUID, sessionUUID string) ([]SandboxCost, error) {
	rows, err := NewSandboxCostMapper(d.mapperDB).SumSession(ctx, organizationUUID, workspaceUUID, sessionUUID)
	if err != nil {
		return nil, err
	}
	costs := make([]SandboxCost, 0, len(rows))
	for _, row := range rows {
		costs = append(costs, SandboxCost(row))
	}
	return costs, nil
}

func (d *DB) SandboxCostReport(ctx context.Context, query SandboxCostQuery) (SandboxCostReport, error) {
	if query.OrganizationUUID == "" || !validCostPeriod(query.StartingAt, query.EndingBefore) {
		return SandboxCostReport{}, ErrInvalidState
	}
	rows, err := NewSandboxCostMapper(d.mapperDB).SumByDay(ctx, sandboxCostReportParams{
		OrganizationUUID: query.OrganizationUUID,
		WorkspaceUUID:    query.WorkspaceUUID,
		StartDate:        query.StartingAt.Format(time.DateOnly),
		EndDate:          query.EndingBefore.Format(time.DateOnly),
	})
	if err != nil {
		return SandboxCostReport{}, err
	}
	var report SandboxCostReport
	for _, row := range rows {
		total := SandboxCostTotal{Currency: row.Currency, Amount: row.Amount, Provisional: row.Provisional}
		if row.UsageDate == nil {
			report.Totals = append(report.Totals, total)
			continue
		}
		report.Daily = append(report.Daily, SandboxCostReportDay{Date: *row.UsageDate, SandboxCostTotal: total})
	}
	return report, nil
}
