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
	Queue            = "sandbox_cost"
	syncKind         = "sandbox_cost_sync"
	syncTimeZone     = "UTC"
	syncTimeout      = 10 * time.Minute
	fullSyncInterval = time.Hour
	day              = 24 * time.Hour
	maxBackfill      = 365 * day
)

type DailyCosts struct {
	Days []db.SandboxCostDay
	AsOf time.Time
}

type Source interface {
	DailyCosts(ctx context.Context, start, end time.Time) (DailyCosts, error)
}

type Store interface {
	SandboxCostSyncState(ctx context.Context) (db.SandboxCostSyncState, error)
	ApplySandboxCostSnapshot(ctx context.Context, snapshot db.SandboxCostSnapshot) (db.SandboxCostChanges, error)
}

type Syncer struct {
	store  Store
	source Source
	cfg    config.SandboxCostConfig
	logger *slog.Logger
	now    func() time.Time
}

func NewSyncer(store Store, source Source, cfg config.SandboxCostConfig, logger *slog.Logger) *Syncer {
	return &Syncer{store: store, source: source, cfg: cfg, logger: logging.LoggerOrDefault(logger), now: time.Now}
}

type syncArgs struct{}

func (syncArgs) Kind() string { return syncKind }

type syncWorker struct {
	river.WorkerDefaults[syncArgs]
	syncer *Syncer
}

func (*syncWorker) Timeout(*river.Job[syncArgs]) time.Duration { return syncTimeout }

func (w *syncWorker) Work(ctx context.Context, _ *river.Job[syncArgs]) error {
	if !w.syncer.cfg.Enabled() {
		return nil
	}
	return w.syncer.Sync(ctx)
}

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
		if found {
			_, err = client.DurablePeriodicJobDelete(ctx, syncKind)
			return err
		}
		return nil
	}
	cron := s.cfg.SyncCron()
	if found && riverjobs.MatchesActiveCron(existing, syncKind, Queue, cron, syncTimeZone) {
		return nil
	}
	_, err = client.DurablePeriodicJobUpsert(ctx, &river.DurablePeriodicJobUpsertOpts{
		ID: syncKind, Kind: syncKind, Queue: Queue, MaxAttempts: 1,
		Schedule: &river.DurablePeriodicJobSchedule{CronExpression: cron, CronTimezone: syncTimeZone},
	})
	return err
}

func (s *Syncer) Sync(ctx context.Context) error {
	now := s.now().UTC()
	state, err := s.store.SandboxCostSyncState(ctx)
	if err != nil {
		return fmt.Errorf("load sandbox cost sync state: %w", err)
	}
	start, full := syncStart(now, state.LastFullSyncAt, s.cfg.CorrectionWindow())
	costs, err := s.source.DailyCosts(ctx, start, now)
	if err != nil {
		return fmt.Errorf("read sandbox costs since %s: %w", start.Format(time.DateOnly), err)
	}
	snapshot := db.SandboxCostSnapshot{Start: start, AsOf: costs.AsOf, Days: costs.Days}
	if full {
		snapshot.FullSyncAt = &now
	}
	changes, err := s.store.ApplySandboxCostSnapshot(ctx, snapshot)
	if err != nil {
		return fmt.Errorf("store sandbox costs since %s: %w", start.Format(time.DateOnly), err)
	}
	s.logger.InfoContext(ctx, "sandbox cost synced",
		"window_start", start.Format(time.DateOnly), "full", full, "as_of", costs.AsOf, "rows", len(costs.Days),
		"upserted_rows", changes.Upserted, "deleted_rows", changes.Deleted, "stale", changes.Stale,
		"duration_ms", s.now().Sub(now).Milliseconds())
	return nil
}

func syncStart(now time.Time, lastFull *time.Time, correction time.Duration) (time.Time, bool) {
	if lastFull == nil {
		return now.Add(-correction).Truncate(day), true
	}
	if now.Sub(*lastFull) >= fullSyncInterval {
		start := lastFull.UTC().Add(-correction)
		if oldest := now.Add(-maxBackfill); start.Before(oldest) {
			start = oldest
		}
		return start.Truncate(day), true
	}
	return now.Add(-day).Truncate(day), false
}
