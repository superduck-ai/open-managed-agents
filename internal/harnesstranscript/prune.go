package harnesstranscript

import (
	"context"
	"errors"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const pruneTimeFetchBatch = 1000

func (s *Service) PruneThread(ctx context.Context, sessionUUID, threadUUID string) error {
	state, found, err := s.database.FindHarnessPruneState(ctx, sessionUUID, threadUUID)
	if err != nil || !found || !state.Idle {
		return err
	}
	bound := min(state.SealedThroughSeq, state.CompactedThroughSeq)
	if bound <= state.PrunedThroughSeq {
		return nil
	}
	upper, err := s.resolvePruneUpper(ctx, sessionUUID, threadUUID, state.PrunedThroughSeq, bound)
	if err != nil || upper <= state.PrunedThroughSeq {
		return err
	}
	fromSeq := state.PrunedThroughSeq + 1
	if err := s.verifyPruneCoverage(ctx, sessionUUID, threadUUID, fromSeq, upper); err != nil {
		s.logger.ErrorContext(ctx, "harness transcript prune verification failed",
			"session_uuid", sessionUUID,
			"thread_uuid", threadUUID,
			"from_seq", fromSeq,
			"to_seq", upper,
			"error", err)
		return err
	}
	if s.policy.DryRun {
		s.logger.InfoContext(ctx, "harness transcript prune dry run",
			"session_uuid", sessionUUID,
			"thread_uuid", threadUUID,
			"from_seq", fromSeq,
			"to_seq", upper,
			"rows", upper-fromSeq+1)
		return nil
	}
	return s.deletePruneBatches(ctx, sessionUUID, threadUUID, fromSeq, upper)
}

func (s *Service) resolvePruneUpper(ctx context.Context, sessionUUID, threadUUID string, pruned, bound int64) (int64, error) {
	cutoff := s.now().UTC().Add(-s.policy.PruneMinAge)
	limitBound := min(bound, pruned+int64(s.policy.PruneMaxRowsPerJob))
	upper := pruned
	after := pruned
	for after < limitBound {
		pageLimit := int(min(int64(pruneTimeFetchBatch), limitBound-after))
		times, err := s.database.ListHarnessEntryTimes(ctx, sessionUUID, threadUUID, after, limitBound, pageLimit)
		if err != nil {
			return 0, err
		}
		if len(times) == 0 {
			break
		}
		for _, item := range times {
			if item.Seq != upper+1 {
				return 0, ErrIntegrity
			}
			if !item.CreatedAt.Before(cutoff) {
				return upper, nil
			}
			upper = item.Seq
		}
		after = times[len(times)-1].Seq
	}
	return upper, nil
}

func (s *Service) verifyPruneCoverage(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) error {
	segments, err := s.database.ListAttachedHarnessSegmentsOverlapping(ctx, sessionUUID, threadUUID, fromSeq, toSeq)
	if err != nil {
		return err
	}
	expected := fromSeq
	for _, seg := range segments {
		if seg.FromSeq > expected || seg.ToSeq < expected {
			return ErrIntegrity
		}
		decoded, err := s.readAndDecodeSegment(ctx, seg)
		if err != nil {
			return err
		}
		overlapFrom := max(seg.FromSeq, expected)
		overlapTo := min(seg.ToSeq, toSeq)
		source, err := s.loadExactRange(ctx, sessionUUID, threadUUID, overlapFrom, overlapTo)
		if err != nil {
			return err
		}
		startIdx := int(overlapFrom - seg.FromSeq)
		endIdx := int(overlapTo-seg.FromSeq) + 1
		if startIdx < 0 || endIdx > len(decoded) || !Equal(decoded[startIdx:endIdx], source) {
			return ErrIntegrity
		}
		expected = overlapTo + 1
		if expected > toSeq {
			return nil
		}
	}
	return ErrIntegrity
}

func (s *Service) deletePruneBatches(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) error {
	batchSize := int64(s.policy.PruneBatchRows)
	for cur := fromSeq; cur <= toSeq; cur += batchSize {
		end := min(cur+batchSize-1, toSeq)
		err := s.database.PruneHarnessEntries(ctx, sessionUUID, threadUUID, cur, end)
		if errors.Is(err, db.ErrHarnessPruneBlocked) || db.IsHarnessPruneContention(err) {
			s.logger.WarnContext(ctx, "harness transcript prune stopped",
				"session_uuid", sessionUUID,
				"thread_uuid", threadUUID,
				"from_seq", cur,
				"to_seq", end,
				"error", err)
			return nil
		}
		if err != nil {
			return err
		}
		s.logger.InfoContext(ctx, "harness transcript entries pruned",
			"session_uuid", sessionUUID,
			"thread_uuid", threadUUID,
			"from_seq", cur,
			"to_seq", end,
			"pruned_through_seq", end)
	}
	return nil
}
