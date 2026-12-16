package sandboxcost

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/riverqueue/river"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
)

const (
	Queue           = "sandbox_cost"
	syncKind        = "sandbox_cost_sync"
	syncJobTimeout  = 10 * time.Minute
	minimumSnooze   = time.Second
	usageDateLayout = "2006-01-02"
	timeZoneUTC     = "UTC"
)

type SyncStore interface {
	EnsureSandboxCostSyncState(ctx context.Context, now time.Time) (db.SandboxCostSyncState, error)
	ReplaceSandboxCostWindow(ctx context.Context, window db.SandboxCostWindow) (db.SandboxCostWindowResult, error)
}

type Syncer struct {
	store  SyncStore
	source DailyCostSource
	cfg    config.SandboxCostConfig
	logger *slog.Logger
	now    func() time.Time
}

func NewSyncer(store SyncStore, source DailyCostSource, cfg config.SandboxCostConfig, logger *slog.Logger) *Syncer {
	return &Syncer{store: store, source: source, cfg: cfg, logger: logging.LoggerOrDefault(logger), now: time.Now}
}

type syncArgs struct{}

func (syncArgs) Kind() string { return syncKind }

func (s *Syncer) Register(workers *river.Workers) {
	river.AddWorker(workers, &syncWorker{syncer: s})
}

func (s *Syncer) Configure(ctx context.Context, client *river.Client[*sql.Tx]) error {
	existing, err := client.DurablePeriodicJobGet(ctx, syncKind)
	if err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	found := err == nil
	if !s.cfg.Enabled() {
		if !found {
			return nil
		}
		_, err := client.DurablePeriodicJobDelete(ctx, syncKind)
		return err
	}
	if _, err := s.store.EnsureSandboxCostSyncState(ctx, s.now()); err != nil {
		return fmt.Errorf("initialize sandbox cost sync state: %w", err)
	}
	cron := s.cfg.SyncCron()
	if found && riverjobs.MatchesActiveCron(existing, syncKind, Queue, cron, timeZoneUTC) {
		return nil
	}
	_, err = client.DurablePeriodicJobUpsert(ctx, &river.DurablePeriodicJobUpsertOpts{
		ID: syncKind, Kind: syncKind, Queue: Queue,
		Schedule: &river.DurablePeriodicJobSchedule{CronExpression: cron, CronTimezone: timeZoneUTC},
	})
	return err
}

type syncWorker struct {
	river.WorkerDefaults[syncArgs]
	syncer *Syncer
}

func (w *syncWorker) Work(ctx context.Context, _ *river.Job[syncArgs]) error {
	if !w.syncer.cfg.Enabled() {
		return nil
	}
	err := w.syncer.Sync(ctx)
	if delay, limited := retryAfter(err); limited {
		return river.JobSnooze(max(delay, minimumSnooze))
	}
	return err
}

func (*syncWorker) Timeout(*river.Job[syncArgs]) time.Duration { return syncJobTimeout }

func (s *Syncer) Sync(ctx context.Context) error {
	started := s.now()
	state, err := s.store.EnsureSandboxCostSyncState(ctx, started)
	if err != nil {
		return fmt.Errorf("load sandbox cost sync state: %w", err)
	}
	start := syncWindowStart(started, s.source.CorrectionWindow(), state.EnabledSince)
	end := started.UTC()
	days, asOf, err := s.fetch(ctx, start, end)
	if err != nil {
		s.logger.WarnContext(ctx, "sandbox cost sync failed", "error", err)
		return err
	}
	result, err := s.store.ReplaceSandboxCostWindow(ctx, db.SandboxCostWindow{
		StartDate: start,
		EndDate:   db.FloorUTCDay(end).AddDate(0, 0, 1),
		SyncedAt:  end,
		AsOf:      asOf,
		Days:      days,
	})
	if err != nil {
		s.logger.ErrorContext(ctx, "sandbox cost sync write failed", "error", err)
		return err
	}
	s.logger.InfoContext(ctx, "sandbox cost synced",
		"window_start", result.StartDate.Format(usageDateLayout), "rows", result.Inserted, "deleted_rows", result.Deleted,
		"dropped_rows", result.Dropped, "as_of", asOf, "duration_ms", s.now().Sub(started).Milliseconds())
	return nil
}

func syncWindowStart(now time.Time, correction time.Duration, enabledSince time.Time) time.Time {
	start := db.FloorUTCDay(now.Add(-correction))
	enabledDay := db.FloorUTCDay(enabledSince)
	if start.Before(enabledDay) {
		return enabledDay
	}
	return start
}

type dayKey struct {
	session  string
	date     string
	currency string
}

func (s *Syncer) fetch(ctx context.Context, start, end time.Time) ([]db.SandboxCostDay, time.Time, error) {
	costs, err := s.source.DailyCosts(ctx, TimeWindow{Start: start, End: end})
	if err != nil {
		return nil, time.Time{}, err
	}
	sums := map[dayKey]*currencySum{}
	provisional := map[dayKey]bool{}
	var order []dayKey
	for _, day := range costs.Days {
		key := dayKey{session: day.SessionUUID, date: day.Day.UTC().Format(usageDateLayout), currency: day.Currency}
		sum, seen := sums[key]
		if !seen {
			sum = &currencySum{}
			sums[key] = sum
			order = append(order, key)
		}
		if err := sum.add(day.Amount, day.Currency); err != nil {
			return nil, time.Time{}, err
		}
		provisional[key] = provisional[key] || day.Provisional
	}
	days := make([]db.SandboxCostDay, 0, len(order))
	for _, key := range order {
		days = append(days, db.SandboxCostDay{SessionUUID: key.session, UsageDate: key.date, Currency: key.currency, Amount: sums[key].String(), Provisional: provisional[key]})
	}
	return days, costs.AsOf, nil
}
