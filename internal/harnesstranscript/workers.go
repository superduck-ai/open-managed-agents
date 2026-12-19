package harnesstranscript

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
)

const (
	Queue               = "harness_transcript"
	sweepID             = "harness_transcript_sweep"
	sealJobTimeout      = 10 * time.Minute
	sweepPageSize       = 100
	sweepMaxPages       = 50
	expiredPendingLimit = 500
)

type sweepArgs struct{}

func (sweepArgs) Kind() string { return sweepID }

type sealArgs struct {
	SessionUUID string `json:"session_uuid"`
	ThreadUUID  string `json:"thread_uuid"`
}

func (sealArgs) Kind() string { return "harness_transcript_seal" }

func (sealArgs) InsertOpts() river.InsertOpts {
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

func (s *Service) Register(workers *river.Workers) {
	river.AddWorker(workers, &sweepWorker{service: s})
	river.AddWorker(workers, &sealWorker{service: s})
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
	for _, target := range targets {
		if _, err := client.Insert(ctx, target, nil); err != nil {
			return err
		}
	}
	return nil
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
	remaining := pageSize * maxPages
	ranges := [2][2]*string{
		{&start, nil},
		{nil, &start},
	}
	for _, bounds := range ranges {
		after, through := bounds[0], bounds[1]
		for remaining > 0 {
			limit := min(pageSize, remaining)
			candidates, err := s.database.ListHarnessSealCandidates(ctx, after, through, int64(s.policy.TargetSegmentEntries), idleBefore, limit)
			if err != nil {
				return nil, err
			}
			for _, thread := range candidates {
				add(sealArgs{SessionUUID: thread.SessionUUID, ThreadUUID: thread.ThreadUUID})
			}
			remaining -= len(candidates)
			if len(candidates) < limit {
				break
			}
			last := candidates[len(candidates)-1].ThreadUUID
			after = &last
		}
	}
	return targets, nil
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
