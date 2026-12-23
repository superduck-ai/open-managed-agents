package harnesstranscript

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
)

const (
	Queue                = "harness_transcript"
	sweepID              = "harness_transcript_sweep"
	sealJobTimeout       = 10 * time.Minute
	sweepPageSize        = 100
	sweepMaxPages        = 50
	sweepInsertBatchSize = 200
	expiredPendingLimit  = 500
)

type sweepArgs struct{}

func (sweepArgs) Kind() string { return sweepID }

type sealArgs struct {
	SessionUUID string `json:"session_uuid"`
	ThreadUUID  string `json:"thread_uuid"`
}

func (sealArgs) Kind() string { return "harness_transcript_seal" }

func uniqueQueueInsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue: Queue,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

func (sealArgs) InsertOpts() river.InsertOpts { return uniqueQueueInsertOpts() }

type pruneArgs struct {
	SessionUUID string `json:"session_uuid"`
	ThreadUUID  string `json:"thread_uuid"`
}

func (pruneArgs) Kind() string                 { return "harness_transcript_prune" }
func (pruneArgs) InsertOpts() river.InsertOpts { return uniqueQueueInsertOpts() }

func (s *Service) Register(workers *river.Workers) {
	river.AddWorker(workers, &sweepWorker{service: s})
	river.AddWorker(workers, &sealWorker{service: s})
	river.AddWorker(workers, &pruneWorker{service: s})
}

func (s *Service) Configure(ctx context.Context, client *river.Client[*sql.Tx]) error {
	existing, err := client.DurablePeriodicJobGet(ctx, sweepID)
	if err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	if err == nil && riverjobs.MatchesActiveCron(existing, sweepID, Queue, "*/5 * * * *", "UTC") {
		return nil
	}
	_, err = client.DurablePeriodicJobUpsert(ctx, &river.DurablePeriodicJobUpsertOpts{
		ID:       sweepID,
		Kind:     sweepID,
		Queue:    Queue,
		Schedule: &river.DurablePeriodicJobSchedule{CronExpression: "*/5 * * * *", CronTimezone: "UTC"},
	})
	return err
}

type sweepWorker struct {
	river.WorkerDefaults[sweepArgs]
	service *Service
}

func insertManyBatched[T river.JobArgs](ctx context.Context, client *river.Client[*sql.Tx], targets []T, batchSize int) error {
	for start := 0; start < len(targets); start += batchSize {
		end := min(start+batchSize, len(targets))
		params := make([]river.InsertManyParams, 0, end-start)
		for _, target := range targets[start:end] {
			params = append(params, river.InsertManyParams{Args: target})
		}
		if _, err := client.InsertMany(ctx, params); err != nil {
			return err
		}
	}
	return nil
}

func (w *sweepWorker) Work(ctx context.Context, _ *river.Job[sweepArgs]) error {
	s := w.service
	if !s.policy.Enabled {
		return nil
	}
	targets, err := s.sweepTargets(ctx, uuid.NewString(), sweepPageSize, sweepMaxPages)
	if err != nil {
		return err
	}
	client := river.ClientFromContext[*sql.Tx](ctx)
	if err := insertManyBatched(ctx, client, targets, sweepInsertBatchSize); err != nil {
		return err
	}
	pruneTargets, err := s.pruneTargets(ctx, uuid.NewString(), sweepPageSize, sweepMaxPages)
	if err != nil {
		return err
	}
	return insertManyBatched(ctx, client, pruneTargets, sweepInsertBatchSize)
}

func scanRotating(
	ctx context.Context,
	start string,
	pageSize, maxPages int,
	fetch func(ctx context.Context, after, through *string, limit int) ([]db.HarnessTranscriptThreadRef, error),
) ([]db.HarnessTranscriptThreadRef, error) {
	seen := make(map[db.HarnessTranscriptThreadRef]struct{})
	var out []db.HarnessTranscriptThreadRef
	remaining := pageSize * maxPages
	ranges := [2][2]*string{
		{&start, nil},
		{nil, &start},
	}
	for _, bounds := range ranges {
		after, through := bounds[0], bounds[1]
		for remaining > 0 {
			limit := min(pageSize, remaining)
			batch, err := fetch(ctx, after, through, limit)
			if err != nil {
				return nil, err
			}
			for _, ref := range batch {
				if _, ok := seen[ref]; ok {
					continue
				}
				seen[ref] = struct{}{}
				out = append(out, ref)
			}
			remaining -= len(batch)
			if len(batch) < limit {
				break
			}
			last := batch[len(batch)-1].ThreadUUID
			after = &last
		}
	}
	return out, nil
}

func (s *Service) sweepTargets(ctx context.Context, start string, pageSize, maxPages int) ([]sealArgs, error) {
	seen := make(map[sealArgs]struct{})
	var targets []sealArgs
	add := func(arg sealArgs) {
		if _, ok := seen[arg]; ok {
			return
		}
		seen[arg] = struct{}{}
		targets = append(targets, arg)
	}
	expired, err := s.database.ListExpiredPendingHarnessThreads(ctx, expiredPendingLimit)
	if err != nil {
		return nil, err
	}
	for _, ref := range expired {
		add(sealArgs{SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID})
	}
	idleBefore := time.Now().UTC().Add(-s.policy.IdleSealAfter)
	refs, err := scanRotating(ctx, start, pageSize, maxPages, func(ctx context.Context, after, through *string, limit int) ([]db.HarnessTranscriptThreadRef, error) {
		return s.database.ListHarnessSealCandidates(ctx, after, through, int64(s.policy.TargetSegmentEntries), idleBefore, limit)
	})
	if err != nil {
		return nil, err
	}
	for _, ref := range refs {
		add(sealArgs{SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID})
	}
	return targets, nil
}

func (s *Service) pruneTargets(ctx context.Context, start string, pageSize, maxPages int) ([]pruneArgs, error) {
	olderBefore := s.now().UTC().Add(-s.policy.PruneMinAge)
	refs, err := scanRotating(ctx, start, pageSize, maxPages, func(ctx context.Context, after, through *string, limit int) ([]db.HarnessTranscriptThreadRef, error) {
		return s.database.ListHarnessPruneCandidates(ctx, after, through, olderBefore, limit)
	})
	if err != nil {
		return nil, err
	}
	out := make([]pruneArgs, len(refs))
	for i, ref := range refs {
		out[i] = pruneArgs{SessionUUID: ref.SessionUUID, ThreadUUID: ref.ThreadUUID}
	}
	return out, nil
}

type sealWorker struct {
	river.WorkerDefaults[sealArgs]
	service *Service
}

func sealJobError(err error) error {
	if errors.Is(err, ErrSegmentTooLarge) {
		return river.JobCancel(err)
	}
	return err
}

func (w *sealWorker) Work(ctx context.Context, job *river.Job[sealArgs]) error {
	if !w.service.policy.Enabled {
		return nil
	}
	return sealJobError(w.service.SealThread(ctx, job.Args.SessionUUID, job.Args.ThreadUUID))
}

func (*sealWorker) Timeout(*river.Job[sealArgs]) time.Duration { return sealJobTimeout }

type pruneWorker struct {
	river.WorkerDefaults[pruneArgs]
	service *Service
}

func (w *pruneWorker) Work(ctx context.Context, job *river.Job[pruneArgs]) error {
	if !w.service.policy.Enabled {
		return nil
	}
	return w.service.PruneThread(ctx, job.Args.SessionUUID, job.Args.ThreadUUID)
}

func (*pruneWorker) Timeout(*river.Job[pruneArgs]) time.Duration { return sealJobTimeout }
