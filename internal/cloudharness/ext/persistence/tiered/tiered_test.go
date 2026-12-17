package tiered_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
)

type fakeRemoteSource struct {
	exists      bool
	messages    []persistence.SequencedMessage
	summary     *harness.CompactionSummary
	rangeErr    error
	rangeCalls  int
	hasIDCalls  int
	returnGapOn int
}

func (f *fakeRemoteSource) appendMsg(id string, msg harness.Message) {
	f.exists = true
	codec := persistence.JSONMessageCodec{}
	raw, _ := codec.EncodeMessage(msg)
	seq := int64(len(f.messages) + 1)
	f.messages = append(f.messages, persistence.SequencedMessage{
		Seq:     seq,
		ID:      id,
		TimeMs:  1734000000000 + seq*1000,
		RawData: raw,
		Message: msg,
	})
}

func (f *fakeRemoteSource) watermark() persistence.Watermark {
	wm := persistence.Watermark{
		Exists:       f.exists,
		MessageCount: int64(len(f.messages)),
	}
	if f.summary != nil && f.summary.UpToOrder > 0 {
		wm.LatestSummaryAt = f.summary.UpToOrder
		wm.LatestSummaryDigest = persistence.SummaryDigest(f.summary.Summary)
	}
	return wm
}

func (f *fakeRemoteSource) LoadWatermark(_ context.Context, _ harness.ThreadID) (persistence.Watermark, error) {
	return f.watermark(), nil
}

func (f *fakeRemoteSource) LoadLatestCompactionSummaryUpTo(_ context.Context, _ harness.ThreadID, _ *int64) (*harness.CompactionSummary, error) {
	if f.summary == nil {
		return nil, nil
	}
	cp := *f.summary
	return &cp, nil
}

func (f *fakeRemoteSource) LoadSequencedHistoryRange(_ context.Context, _ harness.ThreadID, startFrom, upTo *int64) ([]persistence.SequencedMessage, error) {
	f.rangeCalls++
	if f.rangeErr != nil {
		return nil, f.rangeErr
	}
	var out []persistence.SequencedMessage
	for _, msg := range f.messages {
		if startFrom != nil && msg.Seq <= *startFrom {
			continue
		}
		if upTo != nil && msg.Seq > *upTo {
			continue
		}
		out = append(out, msg)
	}
	if f.returnGapOn > 0 && f.rangeCalls == f.returnGapOn && len(out) > 0 {
		out[0].Seq += 10
	}
	return out, nil
}

func (f *fakeRemoteSource) HasMessageID(_ context.Context, _ harness.ThreadID, id string) (bool, error) {
	f.hasIDCalls++
	for _, msg := range f.messages {
		if msg.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func TestTieredCacheHandlesRemoteErrorsUnsupportedDiskAndRollback(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	disk, err := jsonl.New(jsonl.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cache := tiered.New(tiered.Options{Local: disk})
	defer func() { _ = cache.Close() }()

	remoteErr := errors.New("pg down")
	failing := &fakeRemoteSource{rangeErr: remoteErr}
	failing.appendMsg("m1", harness.UserMessage{Text: "hi"})
	if _, err := cache.Load(ctx, failing, "s1", "t-err", failing.watermark()); !errors.Is(err, remoteErr) {
		t.Fatalf("remote error = %v, want %v", err, remoteErr)
	}

	futurePath := disk.FilePath("t-future")
	if err := os.MkdirAll(filepath.Dir(futurePath), 0o700); err != nil {
		t.Fatal(err)
	}
	futureContent, err := jsonl.CompressZstdFrame([]byte(`{"v":99,"session_uuid":"s1","thread_uuid":"t-future","summary_seq":0}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(futurePath, futureContent, 0o600); err != nil {
		t.Fatal(err)
	}
	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.UserMessage{Text: "from remote"})
	loaded, err := cache.Load(ctx, remote, "s1", "t-future", remote.watermark())
	if err != nil || len(loaded.Messages) != 1 {
		t.Fatalf("fallback on future disk version = (%+v, %v)", loaded, err)
	}
	stillFuture, err := os.ReadFile(futurePath)
	if err != nil || string(stillFuture) != string(futureContent) {
		t.Fatalf("tiered cache overwrote newer-version disk file: %q", string(stillFuture))
	}

	gapped := &fakeRemoteSource{returnGapOn: 2}
	gapped.appendMsg("m1", harness.UserMessage{Text: "one"})
	if _, err := cache.Load(ctx, gapped, "s1", "t-gap", gapped.watermark()); err != nil {
		t.Fatal(err)
	}
	gapped.appendMsg("m2", harness.AssistantMessage{Text: "two"})
	rebuilt, err := cache.Load(ctx, gapped, "s1", "t-gap", gapped.watermark())
	if err != nil || len(rebuilt.Messages) != 2 {
		t.Fatalf("gapped delta self-heal = (%+v, %v)", rebuilt, err)
	}

	gapped.messages = gapped.messages[:1]
	rolledBack, err := cache.Load(ctx, gapped, "s1", "t-gap", gapped.watermark())
	if err != nil || len(rolledBack.Messages) != 1 {
		t.Fatalf("rollback self-heal = (%+v, %v)", rolledBack, err)
	}
}

func TestTieredCacheExactHitDeltaCompactionAndL2Hydration(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	disk, err := jsonl.New(jsonl.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cache := tiered.New(tiered.Options{Local: disk})

	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.UserMessage{Text: "u1"})
	remote.appendMsg("m2", harness.AssistantMessage{Text: "a1"})

	first, err := cache.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || len(first.Messages) != 2 || !reflect.DeepEqual(first.MessageSeqs, []int64{1, 2}) || !reflect.DeepEqual(first.MessageTimesMs, []int64{1734000001000, 1734000002000}) {
		t.Fatalf("cold load = (%+v, %v)", first, err)
	}
	remote.rangeCalls = 0

	exact, err := cache.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || remote.rangeCalls != 0 || len(exact.Messages) != 2 {
		t.Fatalf("exact hit = (rangeCalls=%d, len=%d, err=%v)", remote.rangeCalls, len(exact.Messages), err)
	}
	present, err := exact.HasMessageID(ctx, remote, "s1", "m1")
	if err != nil || !present || remote.hasIDCalls != 0 {
		t.Fatalf("in-memory HasMessageID = (%t, %v, remoteCalls=%d)", present, err, remote.hasIDCalls)
	}

	remote.appendMsg("m3", harness.UserMessage{Text: "u2"})
	delta, err := cache.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || remote.rangeCalls != 1 || len(delta.Messages) != 3 || !reflect.DeepEqual(delta.MessageSeqs, []int64{1, 2, 3}) {
		t.Fatalf("delta sync = (rangeCalls=%d, len=%d, seqs=%v, err=%v)", remote.rangeCalls, len(delta.Messages), delta.MessageSeqs, err)
	}

	_ = cache.Close()
	restartedDisk, err := jsonl.New(jsonl.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	restarted := tiered.New(tiered.Options{Local: restartedDisk})
	defer func() { _ = restarted.Close() }()
	remote.rangeCalls = 0

	hydrated, err := restarted.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || remote.rangeCalls != 0 || len(hydrated.Messages) != 3 || !reflect.DeepEqual(hydrated.MessageTimesMs, []int64{1734000001000, 1734000002000, 1734000003000}) {
		t.Fatalf("L2 hydration after restart = (rangeCalls=%d, len=%d, times=%v, err=%v)", remote.rangeCalls, len(hydrated.Messages), hydrated.MessageTimesMs, err)
	}

	remote.summary = &harness.CompactionSummary{UpToOrder: 2, Summary: "summary-v1"}
	compacted, err := restarted.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || len(compacted.Messages) != 2 || !reflect.DeepEqual(compacted.MessageSeqs, []int64{2, 3}) || !reflect.DeepEqual(compacted.MessageTimesMs, []int64{0, 1734000003000}) || !reflect.DeepEqual(compacted.Messages[0], (persistence.JSONMessageCodec{}).SummaryMessage("summary-v1")) {
		t.Fatalf("compaction sync = (%+v, seqs=%v, times=%v, err=%v)", compacted.Messages, compacted.MessageSeqs, compacted.MessageTimesMs, err)
	}

	remote.summary = &harness.CompactionSummary{UpToOrder: 2, Summary: "summary-v2"}
	revised, err := restarted.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || !reflect.DeepEqual(revised.Messages[0], (persistence.JSONMessageCodec{}).SummaryMessage("summary-v2")) {
		t.Fatalf("same-seq summary digest refresh = (%+v, %v)", revised.Messages, err)
	}
}

func TestRestartAfterHistoryRewrite(t *testing.T) {
	root := t.TempDir()
	openCache := func() *tiered.Cache {
		disk, err := jsonl.New(jsonl.Options{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		return tiered.New(tiered.Options{Local: disk})
	}
	first := openCache()
	old := &fakeRemoteSource{}
	old.appendMsg("old", harness.UserMessage{Text: "old"})
	if _, err := first.Load(t.Context(), old, "s", "s", old.watermark()); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	remote := &fakeRemoteSource{}
	remote.appendMsg("new", harness.UserMessage{Text: "new"})
	wm := remote.watermark()
	wm.HistoryEpoch = 1
	restarted := openCache()
	defer func() { _ = restarted.Close() }()
	got, err := restarted.Load(t.Context(), remote, "s", "s", wm)
	if err != nil || len(got.Messages) != 1 || !reflect.DeepEqual(got.Messages[0], harness.UserMessage{Text: "new"}) || remote.rangeCalls != 1 {
		t.Fatalf("replaced history %+v, reads %d, err %v", got.Messages, remote.rangeCalls, err)
	}
}
