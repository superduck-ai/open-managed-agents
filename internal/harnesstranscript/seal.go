package harnesstranscript

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

const (
	entryFetchBatch     = 256
	sizeFetchBatch      = 1000
	recordOverheadBytes = 512
	uploadStepTimeout   = 2 * time.Minute
	objectReadTimeout   = 2 * time.Minute
)

func (s *Service) SealThread(ctx context.Context, sessionUUID, threadUUID string) error {
	for range s.policy.MaxSegmentsPerJob {
		more, err := s.sealStep(ctx, sessionUUID, threadUUID)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	return nil
}

func (s *Service) sealStep(ctx context.Context, sessionUUID, threadUUID string) (bool, error) {
	thread, found, err := s.database.FindHarnessTranscriptThread(ctx, sessionUUID, threadUUID)
	if err != nil || !found {
		return false, err
	}
	pending, hasPending, err := s.database.FindPendingHarnessSegment(ctx, sessionUUID, threadUUID)
	if err != nil {
		return false, err
	}
	if hasPending {
		if s.policy.DryRun {
			s.logger.InfoContext(ctx, "harness transcript pending segment skipped in dry run",
				"session_uuid", pending.SessionUUID,
				"thread_uuid", pending.ThreadUUID,
				"segment_uuid", pending.UUID,
				"from_seq", pending.FromSeq,
				"to_seq", pending.ToSeq)
			return false, nil
		}
		return s.resumePending(ctx, pending)
	}
	if thread.TailSeq <= thread.SealedThroughSeq {
		return false, nil
	}
	toSeq, estimatedBytes, ready, err := s.planNextSegment(ctx, thread)
	if err != nil || !ready {
		return false, err
	}
	if s.policy.DryRun {
		s.logger.InfoContext(ctx, "harness transcript segment dry run",
			"session_uuid", thread.SessionUUID,
			"thread_uuid", thread.ThreadUUID,
			"from_seq", thread.SealedThroughSeq+1,
			"to_seq", toSeq,
			"estimated_bytes", estimatedBytes)
		return false, nil
	}
	entries, err := s.loadExactRange(ctx, thread.SessionUUID, thread.ThreadUUID, thread.SealedThroughSeq+1, toSeq)
	if err != nil {
		return false, err
	}
	return s.uploadAndAttach(ctx, thread, entries)
}

func (s *Service) resumePending(ctx context.Context, pending db.HarnessTranscriptSegment) (bool, error) {
	newToken := uuid.NewString()
	claimed, ok, err := s.database.TakeOverHarnessSegment(ctx, pending.UUID, newToken, s.policy.OwnerTTL)
	if err != nil || !ok {
		return false, err
	}
	decoded, abandon, err := s.readSegmentForResume(ctx, claimed)
	if err != nil {
		return false, err
	}
	if abandon {
		return s.abandonSegment(ctx, claimed, newToken)
	}
	source, err := s.loadExactRange(ctx, claimed.SessionUUID, claimed.ThreadUUID, claimed.FromSeq, claimed.ToSeq)
	if err != nil {
		return false, err
	}
	if !Equal(decoded, source) {
		return s.abandonSegment(ctx, claimed, newToken)
	}
	return s.attachSegment(ctx, claimed, newToken)
}

func (s *Service) readSegmentForResume(ctx context.Context, seg db.HarnessTranscriptSegment) ([]db.HarnessTranscriptEntry, bool, error) {
	decoded, err := s.readAndDecodeSegment(ctx, seg)
	if err == nil {
		return decoded, false, nil
	}
	if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrIntegrity) || errors.Is(err, ErrInvalidSegment) {
		return nil, true, nil
	}
	return nil, false, err
}

func (s *Service) abandonSegment(ctx context.Context, seg db.HarnessTranscriptSegment, ownerToken string) (bool, error) {
	err := s.database.AbandonHarnessSegment(ctx, seg.UUID, ownerToken)
	if errors.Is(err, db.ErrHarnessSegmentOwnership) {
		s.logger.WarnContext(ctx, "harness transcript segment abandon lost ownership",
			"session_uuid", seg.SessionUUID,
			"thread_uuid", seg.ThreadUUID,
			"segment_uuid", seg.UUID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.logger.InfoContext(ctx, "harness transcript pending segment abandoned",
		"session_uuid", seg.SessionUUID,
		"thread_uuid", seg.ThreadUUID,
		"segment_uuid", seg.UUID,
		"from_seq", seg.FromSeq,
		"to_seq", seg.ToSeq)
	return true, nil
}

type segmentPlanner struct {
	service   *Service
	thread    db.HarnessTranscriptThread
	targetNum int
	targetRaw int64
	hardLimit int64
	count     int
	lastSeq   int64
	rawBytes  int64
}

func (p *segmentPlanner) add(ctx context.Context, item db.HarnessTranscriptEntrySize) (bool, error) {
	if item.Seq != p.lastSeq+1 {
		return false, ErrIntegrity
	}
	est := 2*item.DataBytes + recordOverheadBytes
	if p.count > 0 && (p.count >= p.targetNum || p.rawBytes+est > p.targetRaw) {
		return true, nil
	}
	if item.DataBytes > p.hardLimit {
		p.service.logger.ErrorContext(ctx, "harness transcript entry exceeds codec limit",
			"session_uuid", p.thread.SessionUUID,
			"thread_uuid", p.thread.ThreadUUID,
			"entry_seq", item.Seq,
			"entry_bytes", item.DataBytes)
		return false, ErrSegmentTooLarge
	}
	p.count++
	p.lastSeq = item.Seq
	p.rawBytes += est
	return p.count >= p.targetNum || p.rawBytes >= p.targetRaw, nil
}

func (s *Service) planNextSegment(ctx context.Context, thread db.HarnessTranscriptThread) (int64, int64, bool, error) {
	planner := segmentPlanner{
		service:   s,
		thread:    thread,
		targetNum: s.policy.TargetSegmentEntries,
		targetRaw: int64(s.policy.TargetSegmentRawBytes),
		hardLimit: maxRawBytes,
		lastSeq:   thread.SealedThroughSeq,
	}
	for planner.lastSeq < thread.TailSeq {
		sizes, err := s.database.ListHarnessTranscriptEntrySizes(ctx, thread.SessionUUID, thread.ThreadUUID, planner.lastSeq, thread.TailSeq, sizeFetchBatch)
		if err != nil {
			return 0, 0, false, err
		}
		if len(sizes) == 0 {
			break
		}
		for _, item := range sizes {
			done, err := planner.add(ctx, item)
			if err != nil {
				return 0, 0, false, err
			}
			if done {
				return planner.lastSeq, planner.rawBytes, true, nil
			}
		}
	}
	if planner.count == 0 {
		return 0, 0, false, nil
	}
	idleCutoff := time.Now().UTC().Add(-s.policy.IdleSealAfter)
	if thread.IdleSince != nil && thread.IdleSince.Before(idleCutoff) {
		return planner.lastSeq, planner.rawBytes, true, nil
	}
	return 0, 0, false, nil
}

func (s *Service) uploadAndAttach(ctx context.Context, thread db.HarnessTranscriptThread, entries []db.HarnessTranscriptEntry) (bool, error) {
	if s.objects == nil {
		return false, errStorage
	}
	encoded, err := Encode(entries)
	if err != nil {
		if errors.Is(err, ErrSegmentTooLarge) {
			s.logger.ErrorContext(ctx, "harness transcript segment exceeds codec limit after encoding",
				"session_uuid", thread.SessionUUID,
				"thread_uuid", thread.ThreadUUID,
				"from_seq", entries[0].Seq,
				"to_seq", entries[len(entries)-1].Seq)
		}
		return false, err
	}
	segmentUUID := uuid.NewString()
	ownerToken := uuid.NewString()
	seg := db.HarnessTranscriptSegment{
		UUID:             segmentUUID,
		OrganizationUUID: thread.OrganizationUUID,
		WorkspaceUUID:    thread.WorkspaceUUID,
		SessionUUID:      thread.SessionUUID,
		ThreadUUID:       thread.ThreadUUID,
		FromSeq:          entries[0].Seq,
		ToSeq:            entries[len(entries)-1].Seq,
		EntryCount:       encoded.Count,
		Codec:            Codec,
		Bucket:           s.objects.Name(),
		ObjectKey:        ObjectKey(thread, segmentUUID),
		SizeBytes:        int64(len(encoded.Body)),
		RawBytes:         encoded.RawBytes,
		SHA256:           encoded.SHA256,
		OwnerToken:       &ownerToken,
	}
	if err := s.database.RegisterHarnessSegment(ctx, seg, s.policy.OwnerTTL); err != nil {
		if errors.Is(err, db.ErrHarnessSegmentConflict) || errors.Is(err, db.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if err := s.uploadSegment(ctx, seg, encoded.Body); err != nil {
		return false, err
	}
	decoded, err := s.readAndDecodeSegment(ctx, seg)
	if err != nil {
		return false, err
	}
	if !Equal(decoded, entries) {
		return false, ErrIntegrity
	}
	return s.attachSegment(ctx, seg, ownerToken)
}

func (s *Service) uploadSegment(ctx context.Context, seg db.HarnessTranscriptSegment, body []byte) error {
	uploadCtx, cancel := context.WithTimeout(ctx, uploadStepTimeout)
	defer cancel()
	result, err := s.objects.Upload(uploadCtx, seg.ObjectKey, bytes.NewReader(body), storage.UploadOptions{
		Size:        seg.SizeBytes,
		ContentType: "application/zstd",
	})
	if err != nil {
		return err
	}
	if result.Size != seg.SizeBytes {
		return ErrIntegrity
	}
	return nil
}

func (s *Service) readAndDecodeSegment(ctx context.Context, seg db.HarnessTranscriptSegment) ([]db.HarnessTranscriptEntry, error) {
	if s.objects == nil || s.objects.Name() != seg.Bucket || seg.Codec != Codec {
		return nil, errStorage
	}
	readCtx, cancel := context.WithTimeout(ctx, objectReadTimeout)
	defer cancel()
	object, err := s.objects.Open(readCtx, seg.ObjectKey, nil)
	if err != nil {
		return nil, err
	}
	defer object.Body.Close()
	if object.Size >= 0 && object.Size != seg.SizeBytes {
		return nil, ErrIntegrity
	}
	return Decode(object.Body, Expectation{
		Size:     seg.SizeBytes,
		RawBytes: seg.RawBytes,
		SHA256:   seg.SHA256,
		Count:    seg.EntryCount,
		FromSeq:  seg.FromSeq,
		ToSeq:    seg.ToSeq,
	})
}

func (s *Service) attachSegment(ctx context.Context, seg db.HarnessTranscriptSegment, ownerToken string) (bool, error) {
	err := s.database.AttachHarnessSegment(ctx, seg.SessionUUID, seg.ThreadUUID, seg.UUID, ownerToken)
	if errors.Is(err, db.ErrHarnessSegmentOwnership) || errors.Is(err, db.ErrNotFound) {
		s.logger.WarnContext(ctx, "harness transcript segment attach lost ownership",
			"session_uuid", seg.SessionUUID,
			"thread_uuid", seg.ThreadUUID,
			"segment_uuid", seg.UUID,
			"error", err)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.logger.InfoContext(ctx, "harness transcript segment attached",
		"session_uuid", seg.SessionUUID,
		"thread_uuid", seg.ThreadUUID,
		"segment_uuid", seg.UUID,
		"from_seq", seg.FromSeq,
		"to_seq", seg.ToSeq,
		"raw_bytes", seg.RawBytes,
		"size_bytes", seg.SizeBytes)
	return true, nil
}

func (s *Service) loadExactRange(ctx context.Context, sessionUUID, threadUUID string, fromSeq, toSeq int64) ([]db.HarnessTranscriptEntry, error) {
	out := make([]db.HarnessTranscriptEntry, 0, toSeq-fromSeq+1)
	after := fromSeq - 1
	for after < toSeq {
		rows, err := s.database.ListHarnessTranscriptEntries(ctx, sessionUUID, threadUUID, after, toSeq, entryFetchBatch)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		out = append(out, rows...)
		after = rows[len(rows)-1].Seq
	}
	if !contiguousRange(out, fromSeq, toSeq) {
		return nil, ErrIntegrity
	}
	return out, nil
}

func contiguousRange(entries []db.HarnessTranscriptEntry, fromSeq, toSeq int64) bool {
	if toSeq < fromSeq {
		return len(entries) == 0
	}
	if int64(len(entries)) != toSeq-fromSeq+1 {
		return false
	}
	for i, entry := range entries {
		if entry.Seq != fromSeq+int64(i) {
			return false
		}
	}
	return true
}
