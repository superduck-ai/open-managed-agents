package codesessions

import (
	"context"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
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
	service *Service
	logger  *slog.Logger
}

func NewBrainClaimReaper(service *Service, logger *slog.Logger) *BrainClaimReaper {
	return &BrainClaimReaper{
		service: service,
		logger:  logging.LoggerOrDefault(logger),
	}
}

func (r *BrainClaimReaper) Register(workers *river.Workers) {
	if r == nil || workers == nil {
		return
	}
	river.AddWorker(workers, &brainClaimReaperWorker{reaper: r})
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

func (r *BrainClaimReaper) RunOnce(ctx context.Context) (int, error) {
	if r == nil || r.service == nil || r.service.db == nil {
		return 0, nil
	}
	reapCtx, cancel := context.WithTimeout(ctx, brainClaimReapTimeout)
	defer cancel()
	requeued, err := r.service.db.ReapClaimableCodeSessions(reapCtx, brainWorkerLeaseGrace, brainClaimReapBatchLimit)
	if err != nil {
		return 0, err
	}
	if len(requeued) > 0 {
		r.logger.InfoContext(ctx, "requeued recoverable brain code sessions", "count", len(requeued))
		r.service.notifyBrainWork(ctx, requeued[0])
	}
	return len(requeued), nil
}

type brainClaimReaperWorker struct {
	river.WorkerDefaults[brainClaimReapArgs]
	reaper *BrainClaimReaper
}

func (w *brainClaimReaperWorker) Work(ctx context.Context, _ *river.Job[brainClaimReapArgs]) error {
	_, err := w.reaper.RunOnce(ctx)
	return err
}
