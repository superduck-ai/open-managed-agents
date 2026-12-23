package tiered_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
)

type fakeRemoteSource struct {
	exists              bool
	entries             []persistence.SequencedEntry
	checkpointSeq       int64
	compactedThroughSeq int64
	rangeErr            error
	rangeCalls          int
	watermarkCalls      int
	hasIDCalls          int
	returnGapOn         int
}

func testAssistant(text string) harness.AssistantMessage {
	a := harness.TextAssistantMessage(text)
	a.Source = harness.ModelSource("test/model")
	return a
}

func (f *fakeRemoteSource) appendMsg(id string, msg harness.Message) {
	f.exists = true
	codec := persistence.JSONMessageCodec{}
	raw, _ := codec.EncodeMessage(msg)
	seq := int64(len(f.entries) + 1)
	timeMs := 1734000000000 + seq*1000
	f.entries = append(f.entries, persistence.SequencedEntry{
		Seq:     seq,
		ID:      id,
		Kind:    harness.EntryKindMessage,
		TimeMs:  timeMs,
		RawData: raw,
		Entry: harness.SequencedEntry{
			Seq:     seq,
			ID:      id,
			Kind:    harness.EntryKindMessage,
			TimeMs:  timeMs,
			Message: msg,
		},
	})
}

func (f *fakeRemoteSource) appendCheckpoint(throughSeq int64, summary string) int64 {
	f.exists = true
	seq := int64(len(f.entries) + 1)
	seq += 2
	event := harness.SummaryEvent{CompactionID: fmt.Sprintf("cmp-%d", seq), SummaryModel: harness.SummaryModel{Provider: "test", Model: "test/model"}, Summary: []harness.SummaryBlock{{Type: "text", Text: summary}}, ShadowPrice: harness.ShadowPrice{Range: harness.ShadowRange{Start: throughSeq, End: throughSeq}, Seqs: []int64{throughSeq}, Tokens: 10}}
	for _, entry := range harness.NewCompactionGroup(seq-2, throughSeq, nil, event, summary, nil) {
		entry.TimeMs = 1734000000000 + entry.Seq*1000
		raw, err := persistence.EncodeEntryPayload(nil, entry)
		if err != nil {
			panic(err)
		}
		f.entries = append(f.entries, persistence.SequencedEntry{Seq: entry.Seq, ID: entry.ID, Kind: entry.Kind, TimeMs: entry.TimeMs, RawData: raw, Entry: entry})
	}
	f.checkpointSeq = seq
	f.compactedThroughSeq = throughSeq
	return seq
}

func (f *fakeRemoteSource) watermark() persistence.Watermark {
	return persistence.Watermark{
		Exists:              f.exists,
		TailSeq:             int64(len(f.entries)),
		CheckpointSeq:       f.checkpointSeq,
		CompactedThroughSeq: f.compactedThroughSeq,
	}
}

func (f *fakeRemoteSource) LoadWatermark(_ context.Context, _ harness.ThreadID) (persistence.Watermark, error) {
	f.watermarkCalls++
	return f.watermark(), nil
}

func (f *fakeRemoteSource) LoadSequencedEntriesRange(_ context.Context, _ harness.ThreadID, afterSeq, upToSeq *int64) ([]persistence.SequencedEntry, error) {
	f.rangeCalls++
	if f.rangeErr != nil {
		return nil, f.rangeErr
	}
	var out []persistence.SequencedEntry
	for _, item := range f.entries {
		if afterSeq != nil && item.Seq <= *afterSeq {
			continue
		}
		if upToSeq != nil && item.Seq > *upToSeq {
			continue
		}
		out = append(out, item)
	}
	if f.returnGapOn > 0 && f.rangeCalls == f.returnGapOn && len(out) > 0 {
		out[0].Seq += 10
	}
	return out, nil
}

func (f *fakeRemoteSource) HasMessageID(_ context.Context, _ harness.ThreadID, id string) (bool, error) {
	f.hasIDCalls++
	for _, item := range f.entries {
		if item.Kind == harness.EntryKindMessage && item.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func TestTieredCacheHandlesRemoteErrorsUnsupportedDiskAndStaleHint(t *testing.T) {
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
	failing.appendMsg("m1", harness.NewUserMessage("hi", nil))
	if _, err := cache.Load(ctx, failing, "s1", "t-err", failing.watermark()); !errors.Is(err, remoteErr) {
		t.Fatalf("remote error = %v, want %v", err, remoteErr)
	}

	futurePath := disk.FilePath("t-future")
	if err := os.MkdirAll(filepath.Dir(futurePath), 0o700); err != nil {
		t.Fatal(err)
	}
	futureContent, err := jsonl.CompressZstdFrame([]byte(`{"v":99,"session_uuid":"s1","thread_uuid":"t-future","checkpoint_seq":0,"compacted_through_seq":0}` + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(futurePath, futureContent, 0o600); err != nil {
		t.Fatal(err)
	}
	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.NewUserMessage("from remote", nil))
	loaded, err := cache.Load(ctx, remote, "s1", "t-future", remote.watermark())
	if err != nil || len(loaded.Messages) != 1 {
		t.Fatalf("fallback on future disk version = (%+v, %v)", loaded, err)
	}
	stillFuture, err := os.ReadFile(futurePath)
	if err != nil || string(stillFuture) != string(futureContent) {
		t.Fatalf("tiered cache overwrote newer-version disk file: %q", string(stillFuture))
	}

	gapped := &fakeRemoteSource{returnGapOn: 2}
	gapped.appendMsg("m1", harness.NewUserMessage("one", nil))
	if _, err := cache.Load(ctx, gapped, "s1", "t-gap", gapped.watermark()); err != nil {
		t.Fatal(err)
	}
	gapped.appendMsg("m2", testAssistant("two"))
	rebuilt, err := cache.Load(ctx, gapped, "s1", "t-gap", gapped.watermark())
	if err != nil || len(rebuilt.Messages) != 2 {
		t.Fatalf("gapped delta self-heal = (%+v, %v)", rebuilt, err)
	}

	staleHint := persistence.Watermark{Exists: true, TailSeq: 1}
	gapped.watermarkCalls = 0
	gapped.rangeCalls = 0
	refreshed, err := cache.Load(ctx, gapped, "s1", "t-gap", staleHint)
	if err != nil || len(refreshed.Messages) != 2 || gapped.watermarkCalls != 1 || gapped.rangeCalls != 0 {
		t.Fatalf("stale hint re-verify = (len=%d, wmCalls=%d, rangeCalls=%d, err=%v)", len(refreshed.Messages), gapped.watermarkCalls, gapped.rangeCalls, err)
	}
}

func TestTieredCacheExactHitDeltaPartialCompactionAndL2Hydration(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	disk, err := jsonl.New(jsonl.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cache := tiered.New(tiered.Options{Local: disk})

	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.NewUserMessage("u1", nil))
	remote.appendMsg("m2", testAssistant("a1"))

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

	remote.appendMsg("m3", harness.NewUserMessage("u2", nil))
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
	if err != nil || remote.rangeCalls != 0 || !reflect.DeepEqual(hydrated.MessageIDs, []string{"m1", "m2", "m3"}) || len(hydrated.Messages) != 3 || !reflect.DeepEqual(hydrated.MessageTimesMs, []int64{1734000001000, 1734000002000, 1734000003000}) {
		t.Fatalf("L2 hydration after restart = (rangeCalls=%d, len=%d, times=%v, err=%v)", remote.rangeCalls, len(hydrated.Messages), hydrated.MessageTimesMs, err)
	}

	cp1 := remote.appendCheckpoint(2, "summary-v1")
	compacted, err := restarted.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || len(compacted.Messages) != 2 || compacted.CheckpointSeq != cp1 || !reflect.DeepEqual(compacted.MessageSeqs, []int64{2, 3}) || !reflect.DeepEqual(compacted.Messages[0], expectedSummary("summary-v1", cp1)) {
		t.Fatalf("partial compaction sync = (%+v, cp=%d, seqs=%v, err=%v)", compacted.Messages, compacted.CheckpointSeq, compacted.MessageSeqs, err)
	}

	cp2 := remote.appendCheckpoint(2, "summary-v2")
	revised, err := restarted.Load(ctx, remote, "s1", "s1", remote.watermark())
	if err != nil || !reflect.DeepEqual(revised.MessageIDs, []string{harness.CheckpointMessageID(fmt.Sprintf("cmp-%d", cp2)), "m3"}) || len(revised.Messages) != 2 || revised.CheckpointSeq != cp2 || !reflect.DeepEqual(revised.MessageSeqs, []int64{2, 3}) || !reflect.DeepEqual(revised.Messages[0], expectedSummary("summary-v2", cp2)) {
		t.Fatalf("same-cut summary revision = (%+v, cp=%d, seqs=%v, err=%v)", revised.Messages, revised.CheckpointSeq, revised.MessageSeqs, err)
	}
}

func TestColdBuildRejectsMissingMiddleEntry(t *testing.T) {
	ctx := t.Context()
	cache := tiered.New(tiered.Options{})
	defer func() { _ = cache.Close() }()

	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.NewUserMessage("u1", nil))
	remote.appendMsg("m2", testAssistant("a1"))
	remote.appendMsg("m3", harness.NewUserMessage("u2", nil))
	wm := remote.watermark()
	remote.entries = []persistence.SequencedEntry{remote.entries[0], remote.entries[2]}

	if _, err := cache.Load(ctx, remote, "s1", "missing-mid", wm); !errors.Is(err, persistence.ErrIncompleteHistory) {
		t.Fatalf("err = %v, want ErrIncompleteHistory", err)
	}
}

func TestColdBuildRejectsMissingCheckpoint(t *testing.T) {
	ctx := t.Context()
	cache := tiered.New(tiered.Options{})
	defer func() { _ = cache.Close() }()

	remote := &fakeRemoteSource{}
	remote.appendMsg("m1", harness.NewUserMessage("u1", nil))
	remote.appendMsg("m2", testAssistant("a1"))
	remote.appendMsg("m3", harness.NewUserMessage("u2", nil))
	wm := remote.watermark()
	wm.CheckpointSeq = 3
	wm.CompactedThroughSeq = 1

	if _, err := cache.Load(ctx, remote, "s1", "missing-cp", wm); !errors.Is(err, persistence.ErrIncompleteHistory) {
		t.Fatalf("err = %v, want ErrIncompleteHistory", err)
	}
}

func TestExactHitReusesCachedSurface(t *testing.T) {
	ctx := t.Context()
	cache := tiered.New(tiered.Options{})
	defer func() { _ = cache.Close() }()

	remote := &fakeRemoteSource{}
	for i := range 20 {
		remote.appendMsg(fmt.Sprintf("m-%d", i), harness.NewUserMessage(fmt.Sprintf("msg-%d", i), nil))
	}
	wm := remote.watermark()
	first, err := cache.Load(ctx, remote, "s1", "exact-reuse", wm)
	if err != nil || len(first.Messages) != 20 {
		t.Fatalf("initial load = (%d, %v)", len(first.Messages), err)
	}
	first.Messages[0] = harness.NewUserMessage("caller-mutated", nil)
	second, err := cache.Load(ctx, remote, "s1", "exact-reuse", wm)
	if err != nil || len(second.Messages) != 20 {
		t.Fatalf("second load = (%d, %v)", len(second.Messages), err)
	}
	if !reflect.DeepEqual(second.Messages[0], harness.NewUserMessage("msg-0", nil)) {
		t.Fatalf("caller mutation leaked into cached surface: %#v", second.Messages[0])
	}
	allocs := testing.AllocsPerRun(20, func() {
		_, loadErr := cache.Load(ctx, remote, "s1", "exact-reuse", wm)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
	})
	if allocs > 25 {
		t.Fatalf("exact hit allocations = %v, want <= 25", allocs)
	}
}

func TestExactHitAfterSyncCommittedAccountsRebuiltSurface(t *testing.T) {
	ctx := t.Context()
	cache := tiered.New(tiered.Options{})
	defer func() { _ = cache.Close() }()

	remote := &fakeRemoteSource{}
	for i := range 10 {
		remote.appendMsg(fmt.Sprintf("m-%d", i), harness.NewUserMessage(fmt.Sprintf("msg-%d", i), nil))
	}
	if _, err := cache.Load(ctx, remote, "s1", "sync-reaccount", remote.watermark()); err != nil {
		t.Fatal(err)
	}
	remote.appendMsg("m-10", harness.NewUserMessage("msg-10-after-sync-committed-with-extra-text", nil))
	cache.SyncCommitted(ctx, remote, "s1", "sync-reaccount", 10)
	afterSyncBytes := cache.Stats().MemoryBytes
	if _, err := cache.Load(ctx, remote, "s1", "sync-reaccount", remote.watermark()); err != nil {
		t.Fatal(err)
	}
	afterExactBytes := cache.Stats().MemoryBytes
	if afterExactBytes <= afterSyncBytes {
		t.Fatalf("MemoryBytes after rebuilding surface on exact hit = %d, want > afterSyncBytes %d", afterExactBytes, afterSyncBytes)
	}
	if _, err := cache.Load(ctx, remote, "s1", "sync-reaccount", remote.watermark()); err != nil {
		t.Fatal(err)
	}
	if secondExactBytes := cache.Stats().MemoryBytes; secondExactBytes != afterExactBytes {
		t.Fatalf("second exact hit changed MemoryBytes from %d to %d", afterExactBytes, secondExactBytes)
	}
}

func TestTieredCacheMemoryMaxEntriesAndL2RewriteWithoutRawData(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	disk, err := jsonl.New(jsonl.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	cache := tiered.New(tiered.Options{
		MemoryMaxBytes:   64 << 20,
		MemoryMaxEntries: 2,
		Local:            disk,
	})
	defer func() { _ = cache.Close() }()

	loadThread := func(tid string, text string) *fakeRemoteSource {
		remote := &fakeRemoteSource{}
		remote.appendMsg("m1", harness.NewUserMessage(text, nil))
		if _, err := cache.Load(ctx, remote, "s-"+tid, harness.ThreadID(tid), remote.watermark()); err != nil {
			t.Fatal(err)
		}
		return remote
	}

	r1 := loadThread("t1", "one")
	r2 := loadThread("t2", "two")
	if stats := cache.Stats(); stats.MemoryEntries != 2 {
		t.Fatalf("expected 2 entries in L1, got %d", stats.MemoryEntries)
	}

	if _, err := cache.Load(ctx, r1, "s-t1", "t1", r1.watermark()); err != nil {
		t.Fatal(err)
	}

	_ = loadThread("t3", "three")
	if stats := cache.Stats(); stats.MemoryEntries != 2 {
		t.Fatalf("expected L1 capped at 2 entries, got %d", stats.MemoryEntries)
	}

	r1.rangeCalls = 0
	if _, err := cache.Load(ctx, r1, "s-t1", "t1", r1.watermark()); err != nil {
		t.Fatal(err)
	}
	if r1.rangeCalls != 0 || cache.Stats().L1Hits == 0 {
		t.Fatalf("expected t1 to stay in L1 after promotion, rangeCalls=%d stats=%+v", r1.rangeCalls, cache.Stats())
	}

	r2.rangeCalls = 0
	if _, err := cache.Load(ctx, r2, "s-t2", "t2", r2.watermark()); err != nil {
		t.Fatal(err)
	}
	if r2.rangeCalls != 0 || cache.Stats().L2Hydrations != 1 {
		t.Fatalf("expected evicted t2 to hydrate from L2, rangeCalls=%d stats=%+v", r2.rangeCalls, cache.Stats())
	}

	disk.Delete("t2")
	cache.AppendCommitted("s-t2", "t2", 1, []harness.MessageWithID{
		{ID: "m2", Message: testAssistant("appended-after-strip")},
	})
	reloaded, err := disk.Load("s-t2", "t2")
	if err != nil || len(reloaded.Entries) != 2 {
		t.Fatalf("expected AppendCommitted to rewrite full entry without RawData: err=%v entry=%+v", err, reloaded)
	}

	r2.appendMsg("m2", testAssistant("appended-after-strip"))
	r2.appendMsg("m3", harness.NewUserMessage("synced-after-strip", nil))
	disk.Delete("t2")
	cache.SyncCommitted(ctx, r2, "s-t2", "t2", 2)
	reloadedAfterSync, err := disk.Load("s-t2", "t2")
	if err != nil || len(reloadedAfterSync.Entries) != 3 {
		t.Fatalf("expected SyncCommitted to rewrite full entry without RawData: err=%v entry=%+v", err, reloadedAfterSync)
	}
}

func TestTieredCacheAccountsDecodedMessageSizeAcrossTypes(t *testing.T) {
	ctx := t.Context()
	smallCache := tiered.New(tiered.Options{MemoryMaxBytes: 1 << 20})
	largeCache := tiered.New(tiered.Options{MemoryMaxBytes: 8 << 20})

	smallRemote := &fakeRemoteSource{}
	smallRemote.appendMsg("m1", harness.NewUserMessage("hi", nil))
	if _, err := smallCache.Load(ctx, smallRemote, "s1", "t1", smallRemote.watermark()); err != nil {
		t.Fatal(err)
	}

	largeRemote := &fakeRemoteSource{}
	largeRemote.appendMsg("m1", harness.UserMessage{
		Text: strings.Repeat("u", 4096),
		Blocks: []harness.UserContentBlock{{
			Type:      "image",
			MediaType: "image/png",
			Data:      strings.Repeat("b", 4096),
		}},
		Source: &harness.UserMessageSource{
			Kind:     "runtime-context",
			Sections: []harness.ContextSection{{Name: "cwd", Text: strings.Repeat("c", 512)}},
		},
	})
	largeRemote.appendMsg("m2", harness.AssistantMessage{Source: harness.ModelSource("test/model"),
		Blocks: []harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{
				Text:      strings.Repeat("r", 2048),
				Signature: strings.Repeat("s", 512),
			}),
			harness.TextAssistantBlock(strings.Repeat("a", 2048)),
			harness.ToolCallAssistantBlock(harness.ToolCall{
				ID:        "call-1",
				Name:      "bash",
				Arguments: strings.Repeat("x", 1024),
			}),
		},
	})
	largeRemote.appendMsg("m3", harness.ToolResult{
		CallID: "call-1",
		Text:   strings.Repeat("t", 4096),
		Media: []harness.ToolMedia{{
			MediaType: "image/png",
			Data:      strings.Repeat("m", 2048),
		}},
	})
	largeRemote.appendMsg("m4", harness.RequestHeader{
		Reason: harness.RequestHeaderReasonInitial,
		Digest: "digest",
		System: strings.Repeat("p", 4096),
		Tools: []harness.ToolSchema{{
			Name:        "bash",
			Description: strings.Repeat("d", 512),
			InputSchema: []byte(strings.Repeat("j", 512)),
		}},
	})
	largeRemote.appendMsg("m5", harness.UnknownMessage{
		Kind: "custom_ext",
		Raw:  []byte(strings.Repeat("z", 1024)),
	})

	if _, err := largeCache.Load(ctx, largeRemote, "s2", "t2", largeRemote.watermark()); err != nil {
		t.Fatal(err)
	}

	smallBytes := smallCache.Stats().MemoryBytes
	largeBytes := largeCache.Stats().MemoryBytes
	if smallBytes <= 0 || largeBytes < 50000 || largeBytes <= smallBytes*20 {
		t.Fatalf("unexpected accounted memory bytes: small=%d large=%d", smallBytes, largeBytes)
	}
}

func expectedSummary(text string, seq int64) harness.UserMessage {
	m := harness.SummaryMessage(text)
	m.Source.CompactionID = fmt.Sprintf("cmp-%d", seq)
	return m
}
