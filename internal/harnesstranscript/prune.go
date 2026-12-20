package harnesstranscript

import (
	"context"
	"errors"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	pruneTimeFetchBatch    = 1000
	pruneMaxSegmentsPerJob = 20
	pruneMaxRawBytesPerJob = 64 << 20
)

func (s *Service) PruneThread(ctx context.Context, sessionUUID, threadUUID string) error {
	if !s.policy.Enabled || !s.policy.PruneEnabled {
		return nil
	}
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
	segments, err := s.database.ListAttachedHarnessSegmentsOverlapping(ctx, sessionUUID, threadUUID, fromSeq, upper)
	if err != nil {
		return err
	}
	return s.pruneSegmentWindows(ctx, sessionUUID, threadUUID, segments, fromSeq, upper)
}

func (s *Service) pruneSegmentWindows(ctx context.Context, sessionUUID, threadUUID string, segments []db.HarnessTranscriptSegment, fromSeq, upper int64) error {
	expected := fromSeq
	segmentsDone := 0
	budgetHit := false
	var rawBytesDone int64
	for _, seg := range segments {
		if expected > upper {
			break
		}
		if segmentsDone >= s.maxPruneSegments || (segmentsDone > 0 && rawBytesDone+seg.RawBytes > s.maxPruneRawBytes) {
			budgetHit = true
			break
		}
		if seg.FromSeq > expected || seg.ToSeq < expected {
			s.logPruneVerifyFailure(ctx, sessionUUID, threadUUID, expected, upper, ErrIntegrity)
			return ErrIntegrity
		}
		overlapTo := min(seg.ToSeq, upper)
		if err := s.verifyPruneSegmentOverlap(ctx, seg, expected, overlapTo); err != nil {
			s.logPruneVerifyFailure(ctx, sessionUUID, threadUUID, expected, overlapTo, err)
			return err
		}
		if s.policy.DryRun {
			s.logger.InfoContext(ctx, "harness transcript prune dry run",
				"session_uuid", sessionUUID,
				"thread_uuid", threadUUID,
				"from_seq", expected,
				"to_seq", overlapTo,
				"rows", overlapTo-expected+1)
		} else {
			stopped, err := s.deletePruneBatches(ctx, sessionUUID, threadUUID, expected, overlapTo)
			if err != nil {
				return err
			}
			if stopped {
				return nil
			}
		}
		expected = overlapTo + 1
		segmentsDone++
		rawBytesDone += seg.RawBytes
	}
	if !budgetHit && expected <= upper {
		s.logPruneVerifyFailure(ctx, sessionUUID, threadUUID, expected, upper, ErrIntegrity)
		return ErrIntegrity
	}
	return nil
}

func (s *Service) logPruneVerifyFailure(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64, err error) {
	s.logger.ErrorContext(ctx, "harness transcript prune verification failed",
		"session_uuid", sessionUUID,
		"thread_uuid", threadUUID,
		"from_seq", fromSeq,
		"to_seq", toSeq,
		"error", err)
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

func (s *Service) verifyPruneSegmentOverlap(ctx context.Context, seg db.HarnessTranscriptSegment, overlapFrom, overlapTo int64) error {
	decoded, err := s.readAndDecodeSegment(ctx, seg)
	if err != nil {
		return err
	}
	source, err := s.loadExactRange(ctx, seg.SessionUUID, seg.ThreadUUID, overlapFrom, overlapTo)
	if err != nil {
		return err
	}
	startIdx := int(overlapFrom - seg.FromSeq)
	endIdx := int(overlapTo-seg.FromSeq) + 1
	if startIdx < 0 || endIdx > len(decoded) || !Equal(decoded[startIdx:endIdx], source) {
		return ErrIntegrity
	}
	return nil
}

func (s *Service) deletePruneBatches(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) (bool, error) {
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
			return true, nil
		}
		if err != nil {
			return false, err
		}
		s.logger.InfoContext(ctx, "harness transcript entries pruned",
			"session_uuid", sessionUUID,
			"thread_uuid", threadUUID,
			"from_seq", cur,
			"to_seq", end,
			"pruned_through_seq", end)
	}
	return false, nil
}
