package harnessworker

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeHistoryStore struct {
	exists              bool
	checkpointSeq       int64
	compactedThroughSeq int64
	entries             []db.HarnessSequencedEntry
	watermarkCalls      int
	rangeCalls          int
	lastRangeStart      *int64
	lastRangeEnd        *int64
	hasMessageCalls     int
}

func (f *fakeHistoryStore) watermark() db.HarnessThreadWatermark {
	if !f.exists {
		return db.HarnessThreadWatermark{}
	}
	var tailSeq int64
	if len(f.entries) > 0 {
		tailSeq = f.entries[len(f.entries)-1].Seq
	}
	return db.HarnessThreadWatermark{
		Exists:              true,
		TailSeq:             tailSeq,
		CheckpointSeq:       f.checkpointSeq,
		CompactedThroughSeq: f.compactedThroughSeq,
	}
}

func (f *fakeHistoryStore) resetCounters() {
	f.watermarkCalls = 0
	f.rangeCalls = 0
	f.lastRangeStart = nil
	f.lastRangeEnd = nil
	f.hasMessageCalls = 0
}

func (f *fakeHistoryStore) appendText(id string, msg cloudharness.Message) {
	f.exists = true
	seq := int64(len(f.entries) + 1)
	if a, ok := msg.(cloudharness.AssistantMessage); ok && a.Source == nil {
		a.Source = cloudharness.ModelSource("test/model")
		msg = a
	}
	raw, err := db.EncodeHarnessConversationMessage(msg)
	if err != nil {
		panic(err)
	}
	timeMs := 1734000000000 + seq*1000
	f.entries = append(f.entries, db.HarnessSequencedEntry{
		Seq:     seq,
		ID:      id,
		Kind:    cloudharness.EntryKindMessage,
		TimeMs:  timeMs,
		RawData: raw,
		Entry: cloudharness.SequencedEntry{
			Seq:     seq,
			ID:      id,
			Kind:    cloudharness.EntryKindMessage,
			TimeMs:  timeMs,
			Message: msg,
		},
	})
}

func (f *fakeHistoryStore) appendCheckpoint(throughSeq int64, summary string) int64 {
	f.exists = true
	seq := int64(len(f.entries) + 1)
	seq += 2
	event := cloudharness.SummaryEvent{CompactionID: fmt.Sprintf("cmp-%d", seq), SummaryModel: cloudharness.SummaryModel{Provider: "test", Model: "test/model"}, Summary: []cloudharness.SummaryBlock{{Type: "text", Text: summary}}, ShadowPrice: cloudharness.ShadowPrice{Range: cloudharness.ShadowRange{Start: throughSeq, End: throughSeq}, Seqs: []int64{throughSeq}, Tokens: 10}}
	for _, entry := range cloudharness.NewCompactionGroup(seq-2, throughSeq, nil, event, summary, nil) {
		entry.TimeMs = 1734000000000 + entry.Seq*1000
		raw, err := persistence.EncodeEntryPayload(nil, entry)
		if err != nil {
			panic(err)
		}
		f.entries = append(f.entries, db.HarnessSequencedEntry{Seq: entry.Seq, ID: entry.ID, Kind: entry.Kind, TimeMs: entry.TimeMs, RawData: raw, Entry: entry})
	}
	f.checkpointSeq = seq
	f.compactedThroughSeq = throughSeq
	return seq
}

func (f *fakeHistoryStore) LoadWatermark(_ context.Context, _ cloudharness.ThreadID) (db.HarnessThreadWatermark, error) {
	f.watermarkCalls++
	return f.watermark(), nil
}

func (f *fakeHistoryStore) LoadSequencedEntriesRange(_ context.Context, _ cloudharness.ThreadID, afterSeq, upToSeq *int64) ([]db.HarnessSequencedEntry, error) {
	f.rangeCalls++
	if afterSeq != nil {
		v := *afterSeq
		f.lastRangeStart = &v
	} else {
		f.lastRangeStart = nil
	}
	if upToSeq != nil {
		v := *upToSeq
		f.lastRangeEnd = &v
	} else {
		f.lastRangeEnd = nil
	}
	var out []db.HarnessSequencedEntry
	for _, item := range f.entries {
		if afterSeq != nil && item.Seq <= *afterSeq {
			continue
		}
		if upToSeq != nil && item.Seq > *upToSeq {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func (f *fakeHistoryStore) HasMessageID(_ context.Context, _ cloudharness.ThreadID, messageID string) (bool, error) {
	f.hasMessageCalls++
	for _, item := range f.entries {
		if item.Kind == cloudharness.EntryKindMessage && item.ID == messageID {
			return true, nil
		}
	}
	return false, nil
}

func TestConversationCacheColdExactDeltaAndPartialCompaction(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{
		MemoryMaxBytes: 1 << 20,
		DiskDir:        diskDir,
		DiskMaxBytes:   4 << 20,
	})

	store := &fakeHistoryStore{}
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)
	store.appendText("m1", cloudharness.NewUserMessage("hello", nil))
	store.appendText("m2", cloudharness.TextAssistantMessage("world"))

	first, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || len(first.Messages) != 2 || !reflect.DeepEqual(first.MessageSeqs, []int64{1, 2}) {
		t.Fatalf("cold load = (%+v, %v)", first, err)
	}
	store.resetCounters()

	exact, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || store.rangeCalls != 0 || len(exact.Messages) != 2 {
		t.Fatalf("exact hit = (rangeCalls=%d, len=%d, err=%v)", store.rangeCalls, len(exact.Messages), err)
	}
	found, err := exact.HasMessageID(ctx, store, threadID, "m1")
	if err != nil || !found || store.hasMessageCalls != 0 {
		t.Fatalf("HasMessageID hit = (%t, %v, calls=%d)", found, err, store.hasMessageCalls)
	}

	store.appendText("m3", cloudharness.NewUserMessage("follow-up", nil))
	delta, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || store.rangeCalls != 1 || len(delta.Messages) != 3 || !reflect.DeepEqual(delta.MessageSeqs, []int64{1, 2, 3}) {
		t.Fatalf("delta sync = (rangeCalls=%d, seqs=%v, err=%v)", store.rangeCalls, delta.MessageSeqs, err)
	}

	cp1 := store.appendCheckpoint(2, compaction.FrameSummary("summary v1"))
	compacted, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || len(compacted.Messages) != 2 || compacted.CheckpointSeq != cp1 || !reflect.DeepEqual(compacted.MessageSeqs, []int64{2, 3}) {
		t.Fatalf("partial compaction = (cp=%d, seqs=%v, err=%v)", compacted.CheckpointSeq, compacted.MessageSeqs, err)
	}
	if compacted.SummaryUpTo == nil || *compacted.SummaryUpTo != 2 {
		t.Fatalf("SummaryUpTo = %v, want 2", compacted.SummaryUpTo)
	}

	cp2 := store.appendCheckpoint(2, compaction.FrameSummary("summary v2"))
	revised, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || len(revised.Messages) != 2 || revised.CheckpointSeq != cp2 || !reflect.DeepEqual(revised.MessageSeqs, []int64{2, 3}) {
		t.Fatalf("revised summary = (cp=%d, seqs=%v, err=%v)", revised.CheckpointSeq, revised.MessageSeqs, err)
	}
	if got := revised.Messages[0].(cloudharness.UserMessage).Text; !strings.Contains(got, "summary v2") {
		t.Fatalf("revised summary text = %q", got)
	}

	cache2 := NewConversationCache(HistoryCacheOptions{
		MemoryMaxBytes: 1 << 20,
		DiskDir:        diskDir,
		DiskMaxBytes:   4 << 20,
	})
	store.resetCounters()
	hydrated, err := cache2.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || store.rangeCalls != 0 || len(hydrated.Messages) != 2 || hydrated.CheckpointSeq != cp2 || !reflect.DeepEqual(hydrated.MessageSeqs, []int64{2, 3}) {
		t.Fatalf("L2 hydration after restart = (rangeCalls=%d, cp=%d, seqs=%v, err=%v)", store.rangeCalls, hydrated.CheckpointSeq, hydrated.MessageSeqs, err)
	}
}

func TestConversationCacheHandlesCorruptL2AndSyncCommitted(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{
		MemoryMaxBytes:  1 << 20,
		DiskDir:         diskDir,
		DiskMaxBytes:    4 << 20,
		DiskCompression: jsonl.CompressionNone,
	})

	store := &fakeHistoryStore{}
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)
	store.appendText("m1", cloudharness.NewUserMessage("first", nil))

	if _, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark()); err != nil {
		t.Fatal(err)
	}
	store.appendText("m2", cloudharness.TextAssistantMessage("second"))
	cache.SyncCommitted(ctx, store, sessionUUID, threadID, 1)

	store.resetCounters()
	hit, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || store.rangeCalls != 0 || len(hit.Messages) != 2 {
		t.Fatalf("after SyncCommitted = (rangeCalls=%d, len=%d, err=%v)", store.rangeCalls, len(hit.Messages), err)
	}

	if err := os.WriteFile(cache.disk.FilePath(sessionUUID), []byte("corrupt-header"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.EvictThread(sessionUUID)
	rebuilt, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil || len(rebuilt.Messages) != 2 {
		t.Fatalf("corrupt L2 fallback = (len=%d, err=%v)", len(rebuilt.Messages), err)
	}
}

func TestConversationCacheCheckpointIdentityAfterRestart(t *testing.T) {
	store := &fakeHistoryStore{}
	store.appendText("one", cloudharness.NewUserMessage("original", nil))
	store.appendText("two", cloudharness.TextAssistantMessage("retained"))
	want := compaction.CheckpointMessage("private", "cmp-5", "")
	store.appendCheckpoint(1, want.Text)
	opts := HistoryCacheOptions{MemoryMaxBytes: 1 << 20, DiskDir: t.TempDir(), DiskMaxBytes: 4 << 20}
	session := uuid.NewString()
	thread := cloudharness.ThreadID(session)
	cache := NewConversationCache(opts)
	for _, mode := range []string{"cold", "memory", "restart"} {
		if mode == "restart" {
			cache = NewConversationCache(opts)
		}
		store.resetCounters()
		got, err := cache.Load(t.Context(), store, session, thread, store.watermark())
		if err != nil || !reflect.DeepEqual(got.Messages, []cloudharness.Message{want, store.entries[1].Entry.Message}) || !reflect.DeepEqual(got.MessageSeqs, []int64{1, 2}) || got.CheckpointSeq != 5 || got.TailSeq != 6 || got.CompactedThroughSeq != 1 || (mode != "cold" && store.rangeCalls != 0) {
			t.Fatalf("%s history=%+v loads=%d err=%v", mode, got, store.rangeCalls, err)
		}
	}
}
