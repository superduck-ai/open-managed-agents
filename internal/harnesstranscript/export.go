package harnesstranscript

import (
	"bufio"
	"context"
	"io"
	"os"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	exportTimeout    = 30 * time.Minute
	exportBatchBytes = 4 << 20
)

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (s *Service) ExportThread(ctx context.Context, sessionUUID, threadUUID string, dst io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()

	tmp, err := os.CreateTemp("", "harness-transcript-tail-*.jsonl")
	if err != nil {
		return err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()

	tailBuf := bufio.NewWriter(tmp)
	var firstSeq, lastSeq, tailCount int64
	snapshot, err := s.database.LoadHarnessTranscriptSnapshot(ctx, sessionUUID, threadUUID, exportBatchBytes, func(entry db.HarnessTranscriptEntry) error {
		if tailCount == 0 {
			firstSeq = entry.Seq
		} else if entry.Seq != lastSeq+1 {
			return ErrIntegrity
		}
		lastSeq = entry.Seq
		tailCount++
		line, err := EncodeRecord(entry)
		if err != nil {
			return err
		}
		_, err = tailBuf.Write(line)
		return err
	})
	if err != nil {
		return err
	}
	if err := tailBuf.Flush(); err != nil {
		return err
	}
	wantTail := snapshot.TailSeq - snapshot.SealedThroughSeq
	if tailCount != wantTail {
		return ErrIntegrity
	}
	if tailCount > 0 && (firstSeq != snapshot.SealedThroughSeq+1 || lastSeq != snapshot.TailSeq) {
		return ErrIntegrity
	}
	if !segmentsCoverRange(snapshot.Segments, snapshot.SealedThroughSeq) {
		return ErrIntegrity
	}

	out := bufio.NewWriter(dst)
	for _, seg := range snapshot.Segments {
		if err := ctx.Err(); err != nil {
			return err
		}
		decoded, err := s.readAndDecodeSegment(ctx, seg)
		if err != nil {
			return err
		}
		for _, entry := range decoded {
			line, err := EncodeRecord(entry)
			if err != nil {
				return err
			}
			if _, err := out.Write(line); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(out, ctxReader{ctx: ctx, r: tmp}); err != nil {
		return err
	}
	if err := out.Flush(); err != nil {
		return err
	}
	return ctx.Err()
}

func segmentsCoverRange(segments []db.HarnessTranscriptSegment, sealedThroughSeq int64) bool {
	if sealedThroughSeq == 0 {
		return len(segments) == 0
	}
	expected := int64(1)
	for _, seg := range segments {
		if seg.FromSeq != expected || seg.ToSeq < seg.FromSeq {
			return false
		}
		expected = seg.ToSeq + 1
	}
	return expected-1 == sealedThroughSeq
}
