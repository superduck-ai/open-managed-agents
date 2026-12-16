package db

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	SandboxCostGroupWorkspace = "workspace"
	SandboxCostGroupSession   = "session"
	sandboxCostSyncStateName  = "cost_query"
	sandboxCostInsertBatch    = 500
	sandboxCostDateLayout     = "2006-01-02"
)

type SandboxCostSyncState struct {
	EnabledSince time.Time
	LastSyncedAt *time.Time
	LastAsOf     *time.Time
}

type SandboxCostDay struct {
	SessionUUID string
	UsageDate   string
	Currency    string
	Amount      string
	Provisional bool
}

type SandboxCostWindow struct {
	StartDate time.Time
	EndDate   time.Time
	SyncedAt  time.Time
	AsOf      time.Time
	Days      []SandboxCostDay
}

type SandboxCostWindowResult struct {
	StartDate time.Time
	Deleted   int64
	Inserted  int64
	Dropped   int
}

type SessionSandboxCostQuery struct {
	OrganizationUUID string
	WorkspaceUUID    string
	SessionUUIDs     []string
	CreatedSince     time.Time
}

type SessionSandboxCost struct {
	SessionUUID       string
	SandboxUUID       string
	ProviderSandboxID string
	Observed          bool
	Amount            string
	Currency          string
	AsOf              time.Time
	StableAfter       time.Time
}

type SandboxCostObservation struct {
	WorkspaceUUID string
	SandboxUUID   string
	Amount        string
	Currency      string
	AsOf          time.Time
	StableAfter   time.Time
}

type SandboxCostQuery struct {
	OrganizationUUID    string
	WorkspaceExternalID string
	GroupBy             string
	StartingAt          time.Time
	EndingBefore        time.Time
}

type SandboxCostAmount struct {
	Currency string
	Amount   string
}

type SandboxCostGroup struct {
	ID       string
	Label    string
	Currency string
	Amount   string
}

type SandboxCostReportDay struct {
	Date        string
	Currency    string
	Amount      string
	Provisional bool
	Groups      []SandboxCostGroup
}

type SandboxCostReport struct {
	SyncedAt *time.Time
	Totals   []SandboxCostAmount
	Daily    []SandboxCostReportDay
	Groups   []SandboxCostGroup
}

func (d *DB) EnsureSandboxCostSyncState(ctx context.Context, now time.Time) (SandboxCostSyncState, error) {
	mapper := NewSandboxCostMapper(d.mapperDB)
	if err := mapper.EnsureSyncState(ctx, sandboxCostSyncStateName, now.UTC()); err != nil {
		return SandboxCostSyncState{}, err
	}
	row, found, err := mapper.FindSyncState(ctx, sandboxCostSyncStateName)
	if err != nil {
		return SandboxCostSyncState{}, err
	}
	if !found {
		return SandboxCostSyncState{}, ErrNotFound
	}
	return sandboxCostSyncStateFromRow(row), nil
}

func (d *DB) FindSandboxCostSyncState(ctx context.Context) (SandboxCostSyncState, bool, error) {
	row, found, err := NewSandboxCostMapper(d.mapperDB).FindSyncState(ctx, sandboxCostSyncStateName)
	if err != nil || !found {
		return SandboxCostSyncState{}, found, err
	}
	return sandboxCostSyncStateFromRow(row), true, nil
}

func (d *DB) ReplaceSandboxCostWindow(ctx context.Context, window SandboxCostWindow) (SandboxCostWindowResult, error) {
	if !window.EndDate.After(window.StartDate) {
		return SandboxCostWindowResult{}, ErrInvalidState
	}
	var result SandboxCostWindowResult
	err := d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewSandboxCostMapper(executor)
		state, err := mapper.LockSyncState(ctx, sandboxCostSyncStateName)
		if err != nil {
			return fmt.Errorf("lock sandbox cost sync state: %w", err)
		}
		start := laterUTCDay(window.StartDate, state.EnabledSince)
		if !window.EndDate.After(start) {
			result.StartDate = start
			return nil
		}
		days := sandboxCostDaysWithin(window.Days, start, window.EndDate)
		result = SandboxCostWindowResult{StartDate: start}
		if result.Deleted, err = mapper.DeleteDailyWindow(ctx, start.Format(sandboxCostDateLayout), window.EndDate.Format(sandboxCostDateLayout)); err != nil {
			return fmt.Errorf("delete sandbox cost window: %w", err)
		}
		for batch := range slices.Chunk(days, sandboxCostInsertBatch) {
			inserted, err := mapper.InsertDailyRows(ctx, sandboxCostDailyInsertParams{SyncedAt: window.SyncedAt, Rows: batch})
			if err != nil {
				return fmt.Errorf("insert sandbox cost rows: %w", err)
			}
			result.Inserted += inserted
		}
		result.Dropped = len(days) - int(result.Inserted)
		return mapper.UpdateSyncState(ctx, sandboxCostSyncStateParams{Name: sandboxCostSyncStateName, LastSyncedAt: window.SyncedAt, LastAsOf: window.AsOf})
	})
	return result, err
}

func (d *DB) ListSessionSandboxCosts(ctx context.Context, query SessionSandboxCostQuery) ([]SessionSandboxCost, error) {
	if len(query.SessionUUIDs) == 0 {
		return []SessionSandboxCost{}, nil
	}
	rows, err := NewSandboxCostMapper(d.mapperDB).ListSessionSandboxes(ctx, sessionSandboxCostParams(query))
	if err != nil {
		return nil, err
	}
	costs := make([]SessionSandboxCost, 0, len(rows))
	for _, row := range rows {
		cost := SessionSandboxCost{SessionUUID: row.SessionUUID, SandboxUUID: row.UUID, ProviderSandboxID: row.ProviderSandboxID}
		if row.CostStableAfter != nil && row.CostAsOf != nil && row.CostAmount != nil && row.CostCurrency != nil {
			cost.Observed = true
			cost.Amount = *row.CostAmount
			cost.Currency = *row.CostCurrency
			cost.AsOf = row.CostAsOf.UTC()
			cost.StableAfter = row.CostStableAfter.UTC()
		}
		costs = append(costs, cost)
	}
	return costs, nil
}

func (d *DB) RecordSandboxCostObservation(ctx context.Context, cost SandboxCostObservation) error {
	_, err := NewSandboxCostMapper(d.mapperDB).RecordCostObservation(ctx, sandboxCostObservationParams(cost))
	return err
}

func (d *DB) SandboxCostReport(ctx context.Context, query SandboxCostQuery) (SandboxCostReport, error) {
	if err := validateSandboxCostQuery(query); err != nil {
		return SandboxCostReport{}, err
	}
	params := sandboxCostReportParams{
		OrganizationUUID:    query.OrganizationUUID,
		WorkspaceExternalID: query.WorkspaceExternalID,
		StartDate:           query.StartingAt.Format(sandboxCostDateLayout),
		EndDate:             query.EndingBefore.Format(sandboxCostDateLayout),
	}
	mapper := NewSandboxCostMapper(d.mapperDB)
	list := mapper.ListDailyByWorkspace
	if query.GroupBy == SandboxCostGroupSession {
		list = mapper.ListDailyBySession
	}
	rows, err := list(ctx, params)
	if err != nil {
		return SandboxCostReport{}, err
	}
	report, err := aggregateSandboxCostRows(rows)
	if err != nil {
		return SandboxCostReport{}, err
	}
	state, found, err := mapper.FindSyncState(ctx, sandboxCostSyncStateName)
	if err != nil {
		return SandboxCostReport{}, err
	}
	if found {
		report.SyncedAt = state.LastSyncedAt
	}
	return report, nil
}

func validateSandboxCostQuery(query SandboxCostQuery) error {
	if query.OrganizationUUID == "" || query.StartingAt.IsZero() || !query.EndingBefore.After(query.StartingAt) {
		return ErrInvalidState
	}
	if query.EndingBefore.Sub(query.StartingAt) > runtimeCostMaxDays*24*time.Hour {
		return ErrInvalidState
	}
	if query.GroupBy != SandboxCostGroupWorkspace && query.GroupBy != SandboxCostGroupSession {
		return ErrInvalidState
	}
	return nil
}

func sandboxCostSyncStateFromRow(row sandboxCostSyncStateRow) SandboxCostSyncState {
	return SandboxCostSyncState{EnabledSince: row.EnabledSince.UTC(), LastSyncedAt: row.LastSyncedAt, LastAsOf: row.LastAsOf}
}

func laterUTCDay(start, enabledSince time.Time) time.Time {
	enabledDay := FloorUTCDay(enabledSince)
	if start.Before(enabledDay) {
		return enabledDay
	}
	return FloorUTCDay(start)
}

func FloorUTCDay(value time.Time) time.Time {
	utc := value.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
}

func sandboxCostDaysWithin(days []SandboxCostDay, start, end time.Time) []sandboxCostDailyValue {
	values := make([]sandboxCostDailyValue, 0, len(days))
	for _, day := range days {
		date, err := time.Parse(sandboxCostDateLayout, day.UsageDate)
		if err != nil || date.Before(start) || !date.Before(end) {
			continue
		}
		values = append(values, sandboxCostDailyValue(day))
	}
	return values
}

type sandboxCostAccumulator struct {
	keys    []string
	amounts map[string]*big.Rat
}

func newSandboxCostAccumulator() *sandboxCostAccumulator {
	return &sandboxCostAccumulator{amounts: map[string]*big.Rat{}}
}

func (a *sandboxCostAccumulator) add(key string, amount *big.Rat) {
	total, ok := a.amounts[key]
	if !ok {
		total = new(big.Rat)
		a.amounts[key] = total
		a.keys = append(a.keys, key)
	}
	total.Add(total, amount)
}

func (a *sandboxCostAccumulator) amount(key string) string {
	return a.amounts[key].FloatString(6)
}

type sandboxCostGroupKey struct {
	id       string
	label    string
	currency string
}

func aggregateSandboxCostRows(rows []sandboxCostReportRow) (SandboxCostReport, error) {
	report := SandboxCostReport{Totals: []SandboxCostAmount{}, Daily: []SandboxCostReportDay{}, Groups: []SandboxCostGroup{}}
	totals := newSandboxCostAccumulator()
	groups := newSandboxCostAccumulator()
	groupKeys := map[string]sandboxCostGroupKey{}
	dayIndex := map[string]int{}
	dayTotals := newSandboxCostAccumulator()
	for _, row := range rows {
		amount, ok := new(big.Rat).SetString(row.Amount)
		if !ok {
			return SandboxCostReport{}, fmt.Errorf("invalid sandbox cost amount %q", row.Amount)
		}
		totals.add(row.Currency, amount)
		groupKey := row.Currency + "\x00" + row.GroupID
		groupKeys[groupKey] = sandboxCostGroupKey{id: row.GroupID, label: row.GroupLabel, currency: row.Currency}
		groups.add(groupKey, amount)
		dayKey := row.UsageDate + "\x00" + row.Currency
		index, ok := dayIndex[dayKey]
		if !ok {
			index = len(report.Daily)
			dayIndex[dayKey] = index
			report.Daily = append(report.Daily, SandboxCostReportDay{Date: row.UsageDate, Currency: row.Currency, Groups: []SandboxCostGroup{}})
		}
		dayTotals.add(dayKey, amount)
		day := &report.Daily[index]
		day.Provisional = day.Provisional || row.Provisional
		day.Groups = append(day.Groups, SandboxCostGroup{ID: row.GroupID, Label: row.GroupLabel, Currency: row.Currency, Amount: amount.FloatString(6)})
	}
	for index := range report.Daily {
		day := &report.Daily[index]
		day.Amount = dayTotals.amount(day.Date + "\x00" + day.Currency)
	}
	for _, currency := range totals.keys {
		report.Totals = append(report.Totals, SandboxCostAmount{Currency: currency, Amount: totals.amount(currency)})
	}
	for _, key := range groups.keys {
		group := groupKeys[key]
		report.Groups = append(report.Groups, SandboxCostGroup{ID: group.id, Label: group.label, Currency: group.currency, Amount: groups.amount(key)})
	}
	slices.SortStableFunc(report.Groups, func(a, b SandboxCostGroup) int {
		return compareSandboxCostAmounts(b.Amount, a.Amount)
	})
	return report, nil
}

func compareSandboxCostAmounts(a, b string) int {
	left, _ := new(big.Rat).SetString(a)
	right, _ := new(big.Rat).SetString(b)
	return left.Cmp(right)
}
