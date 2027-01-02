package codesessions

import (
	"context"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	BrainClaimReaperQueue    = "brain_claim_reaper"
	brainClaimReapInterval   = 15 * time.Second
	brainClaimReapBatchLimit = 100
	brainClaimReapTimeout    = 10 * time.Second
)

type brainClaimReapArgs struct{}

func (brainClaimReapArgs) Kind() string { return BrainClaimReaperQueue }

func (brainClaimReapArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       BrainClaimReaperQueue,
		MaxAttempts: 1,
		UniqueOpts:  river.UniqueOpts{ByPeriod: brainClaimReapInterval},
	}
}

type BrainClaimReaper struct {
	river.WorkerDefaults[brainClaimReapArgs]
	database   *db.DB
	service    *Service
	logger     *slog.Logger
	batchLimit int
}

func NewBrainClaimReaper(database *db.DB, service *Service, logger *slog.Logger) *BrainClaimReaper {
	if database == nil && service != nil {
		database = service.db
	}
	return &BrainClaimReaper{
		database:   database,
		service:    service,
		logger:     logging.LoggerOrDefault(logger),
		batchLimit: brainClaimReapBatchLimit,
	}
}

func (r *BrainClaimReaper) Register(workers *river.Workers) {
	if r == nil || workers == nil {
		return
	}
	river.AddWorker(workers, r)
}

func (r *BrainClaimReaper) PeriodicJob() *river.PeriodicJob {
	return river.NewPeriodicJob(
		river.PeriodicInterval(brainClaimReapInterval),
		func() (river.JobArgs, *river.InsertOpts) {
			return brainClaimReapArgs{}, nil
		},
		&river.PeriodicJobOpts{RunOnStart: true},
	)
}

func (r *BrainClaimReaper) Work(ctx context.Context, _ *river.Job[brainClaimReapArgs]) error {
	_, err := r.RunOnce(ctx)
	return err
}

func (r *BrainClaimReaper) RunOnce(ctx context.Context) (int, error) {
	reapCtx, cancel := context.WithTimeout(ctx, brainClaimReapTimeout)
	defer cancel()
	limit := r.batchLimit
	if limit <= 0 {
		limit = brainClaimReapBatchLimit
	}
	total := 0
	var firstID string
	for {
		requeued, err := r.database.ReapClaimableCodeSessions(reapCtx, brainWorkerLeaseGrace, limit)
		if len(requeued) > 0 {
			if firstID == "" {
				firstID = requeued[0]
			}
			total += len(requeued)
		}
		if err != nil {
			if total > 0 && r.service != nil {
				r.service.notifyBrainWork(ctx, firstID)
			}
			return total, err
		}
		if len(requeued) < limit || reapCtx.Err() != nil {
			break
		}
	}
	if total > 0 {
		r.logger.InfoContext(ctx, "requeued recoverable brain code sessions", "count", total)
		if r.service != nil {
			r.service.notifyBrainWork(ctx, firstID)
		}
	}
	return total, nil
}
