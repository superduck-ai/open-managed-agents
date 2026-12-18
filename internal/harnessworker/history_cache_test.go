package harnessworker

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type fakeHistoryStore struct {
	exists          bool
	stateVersion    uint64
	summary         *cloudharness.CompactionSummary
	messages        []db.HarnessSequencedMessage
	watermarkCalls  int
	summaryCalls    int
	rangeCalls      int
	lastRangeStart  *int64
	lastRangeEnd    *int64
	hasMessageCalls int
}

func (f *fakeHistoryStore) watermark() db.HarnessThreadWatermark {
	if !f.exists {
		return db.HarnessThreadWatermark{}
	}
	var maxSeq int64
	if len(f.messages) > 0 {
		maxSeq = f.messages[len(f.messages)-1].Seq
	}
	var summarySeq int64
	var summaryDigest string
	if f.summary != nil {
		summarySeq = f.summary.UpToOrder
		summaryDigest = db.HarnessSummaryDigest(f.summary.Summary)
	}
	return db.HarnessThreadWatermark{
		Exists:              true,
		MessageCount:        maxSeq,
		StateVersion:        f.stateVersion,
		LatestSummaryAt:     summarySeq,
		LatestSummaryDigest: summaryDigest,
	}
}

func (f *fakeHistoryStore) resetCounters() {
	f.watermarkCalls = 0
	f.summaryCalls = 0
	f.rangeCalls = 0
	f.lastRangeStart = nil
	f.lastRangeEnd = nil
	f.hasMessageCalls = 0
}

func (f *fakeHistoryStore) appendText(id string, msg cloudharness.Message) {
	f.exists = true
	seq := int64(len(f.messages) + 1)
	raw, err := db.EncodeHarnessConversationMessage(msg)
	if err != nil {
		panic(err)
	}
	f.messages = append(f.messages, db.HarnessSequencedMessage{
		Seq:     seq,
		ID:      id,
		TimeMs:  1734000000000 + seq*1000,
		Message: msg,
		RawData: raw,
	})
}

func (f *fakeHistoryStore) LoadWatermark(_ context.Context, _ cloudharness.ThreadID) (db.HarnessThreadWatermark, error) {
	f.watermarkCalls++
	return f.watermark(), nil
}

func (f *fakeHistoryStore) LoadLatestCompactionSummaryUpTo(_ context.Context, _ cloudharness.ThreadID, upToOrder *int64) (*cloudharness.CompactionSummary, error) {
	f.summaryCalls++
	if f.summary == nil {
		return nil, nil
	}
	if upToOrder != nil && f.summary.UpToOrder > *upToOrder {
		return nil, nil
	}
	copied := *f.summary
	return &copied, nil
}

func (f *fakeHistoryStore) LoadSequencedHistoryRange(_ context.Context, _ cloudharness.ThreadID, startFrom, upTo *int64) ([]db.HarnessSequencedMessage, error) {
	f.rangeCalls++
	if startFrom != nil {
		v := *startFrom
		f.lastRangeStart = &v
	} else {
		f.lastRangeStart = nil
	}
	if upTo != nil {
		v := *upTo
		f.lastRangeEnd = &v
	} else {
		f.lastRangeEnd = nil
	}
	var out []db.HarnessSequencedMessage
	for _, msg := range f.messages {
		if startFrom != nil && msg.Seq <= *startFrom {
			continue
		}
		if upTo != nil && msg.Seq > *upTo {
			continue
		}
		out = append(out, msg)
	}
	return out, nil
}

func (f *fakeHistoryStore) HasMessageID(_ context.Context, _ cloudharness.ThreadID, messageID string) (bool, error) {
	f.hasMessageCalls++
	for _, msg := range f.messages {
		if msg.ID == messageID {
			return true, nil
		}
	}
	return false, nil
}

func TestConversationCacheExactHitDeltaAndHasMessageID(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)

	store := &fakeHistoryStore{}
	store.appendText("m1", cloudharness.UserMessage{Text: "hello"})
	store.appendText("m2", cloudharness.AssistantMessage{Text: "world"})
	store.appendText("m3", cloudharness.UserMessage{Text: "turn 2"})

	loaded, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Messages) != 3 || !reflect.DeepEqual(loaded.MessageTimesMs, []int64{1734000001000, 1734000002000, 1734000003000}) || cache.Stats().ColdLoads != 1 || store.rangeCalls != 1 {
		t.Fatalf("cold load unexpected: len=%d times=%v stats=%+v rangeCalls=%d", len(loaded.Messages), loaded.MessageTimesMs, cache.Stats(), store.rangeCalls)
	}

	store.resetCounters()
	hasKnown, err := loaded.HasMessageID(ctx, store, threadID, "m2")
	if err != nil || !hasKnown || store.hasMessageCalls != 0 {
		t.Fatalf("HasMessageID known failed: has=%t calls=%d err=%v", hasKnown, store.hasMessageCalls, err)
	}
	hasUnknown, err := loaded.HasMessageID(ctx, store, threadID, "m999")
	if err != nil || hasUnknown || store.hasMessageCalls != 0 {
		t.Fatalf("HasMessageID unknown on uncompacted thread queried store: has=%t calls=%d err=%v", hasUnknown, store.hasMessageCalls, err)
	}

	loadedHit, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if store.rangeCalls != 0 || store.watermarkCalls != 0 || store.summaryCalls != 0 || cache.Stats().ExactHits != 1 {
		t.Fatalf("exact hit issued store queries: range=%d wm=%d sum=%d stats=%+v", store.rangeCalls, store.watermarkCalls, store.summaryCalls, cache.Stats())
	}
	if !reflect.DeepEqual(loadedHit.Messages, loaded.Messages) {
		t.Fatalf("exact hit messages mismatch: %+v vs %+v", loadedHit.Messages, loaded.Messages)
	}

	store.appendText("m4", cloudharness.AssistantMessage{Text: "turn 2 reply"})
	store.appendText("m5", cloudharness.UserMessage{Text: "turn 3"})
	store.resetCounters()

	loadedDelta, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 3 || store.lastRangeEnd == nil || *store.lastRangeEnd != 5 {
		t.Fatalf("delta sync did not fetch exact tail (3..5]: calls=%d start=%v end=%v", store.rangeCalls, store.lastRangeStart, store.lastRangeEnd)
	}
	if len(loadedDelta.Messages) != 5 || cache.Stats().DeltaSyncs != 1 || cache.Stats().L1Hits != 2 {
		t.Fatalf("delta sync result unexpected: len=%d stats=%+v", len(loadedDelta.Messages), cache.Stats())
	}
	if cache.Stats().LastLoad == nil || cache.Stats().LastLoad.Source != "l1_memory" || cache.Stats().LastLoad.SyncMode != "delta_sync" || cache.Stats().LastLoad.PGRowsFetched != 2 || cache.Stats().LastLoad.ReusedMsgs != 3 {
		t.Fatalf("last load observation unexpected: %+v", cache.Stats().LastLoad)
	}

	cache.AppendCommitted(sessionUUID, string(threadID), 5, []cloudharness.MessageWithID{
		{ID: "m6", Message: cloudharness.AssistantMessage{Text: "turn 3 committed"}},
	})
	store.appendText("m6", cloudharness.AssistantMessage{Text: "turn 3 committed"})
	store.resetCounters()
	loadedAfterCommit, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(loadedAfterCommit.Messages) != 6 || store.rangeCalls != 0 || cache.Stats().ExactHits != 2 {
		t.Fatalf("post-commit write-through should yield 0-row exact hit: len=%d rangeCalls=%d stats=%+v", len(loadedAfterCommit.Messages), store.rangeCalls, cache.Stats())
	}
}

func TestConversationCacheL1EvictionAndL2DiskHydrationWithCrashSelfHeal(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{
		MemoryMaxBytes: 2400,
		DiskDir:        diskDir,
	})

	sessionA := uuid.NewString()
	threadA := cloudharness.ThreadID(sessionA)
	storeA := &fakeHistoryStore{}
	for i := 1; i <= 3; i++ {
		storeA.appendText(fmt.Sprintf("a-%d", i), cloudharness.UserMessage{Text: fmt.Sprintf("payload-a-%d-%s", i, "0123456789abcdef")})
	}
	if _, err := cache.Load(ctx, storeA, sessionA, threadA, storeA.watermark()); err != nil {
		t.Fatal(err)
	}
	if cache.Stats().MemoryEntries != 1 {
		t.Fatalf("expected 1 L1 entry after loading sessionA, got %d", cache.Stats().MemoryEntries)
	}

	sessionB := uuid.NewString()
	threadB := cloudharness.ThreadID(sessionB)
	storeB := &fakeHistoryStore{}
	for i := 1; i <= 3; i++ {
		storeB.appendText(fmt.Sprintf("b-%d", i), cloudharness.UserMessage{Text: fmt.Sprintf("payload-b-%d-%s", i, "fedcba9876543210")})
	}
	if _, err := cache.Load(ctx, storeB, sessionB, threadB, storeB.watermark()); err != nil {
		t.Fatal(err)
	}
	if cache.Stats().MemoryEntries != 1 {
		t.Fatalf("expected sessionA evicted when loading sessionB, got %d L1 entries", cache.Stats().MemoryEntries)
	}

	storeA.resetCounters()
	hydrated, err := cache.Load(ctx, storeA, sessionA, threadA, storeA.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if storeA.rangeCalls != 0 || cache.Stats().L2Hydrations != 1 || len(hydrated.Messages) != 3 {
		t.Fatalf("expected L2 disk hydration with 0 store range queries: rangeCalls=%d stats=%+v len=%d", storeA.rangeCalls, cache.Stats(), len(hydrated.Messages))
	}

	jsonlPath := cache.disk.FilePath(string(threadA))
	file, err := os.OpenFile(jsonlPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte{0x28, 0xB5}); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	_ = file.Close()

	restartedCache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir})
	storeA.appendText("a-4", cloudharness.AssistantMessage{Text: "recovered after sigkill"})
	storeA.resetCounters()

	recovered, err := restartedCache.Load(ctx, storeA, sessionA, threadA, storeA.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if restartedCache.Stats().L2Hydrations != 1 || restartedCache.Stats().DeltaSyncs != 1 {
		t.Fatalf("crash recovery did not hydrate L2 prefix + delta fetch tail: stats=%+v", restartedCache.Stats())
	}
	if storeA.rangeCalls != 1 || storeA.lastRangeStart == nil || *storeA.lastRangeStart != 3 {
		t.Fatalf("expected delta fetch starting after truncated seq 3: calls=%d start=%v", storeA.rangeCalls, storeA.lastRangeStart)
	}
	if len(recovered.Messages) != 4 {
		t.Fatalf("recovered len = %d, want 4", len(recovered.Messages))
	}
}

func TestConversationCacheCompactionSyncAndRollbackSelfHeal(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)

	store := &fakeHistoryStore{}
	for i := 1; i <= 4; i++ {
		store.appendText(fmt.Sprintf("m%d", i), cloudharness.UserMessage{Text: fmt.Sprintf("msg-%d", i)})
	}
	if _, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark()); err != nil {
		t.Fatal(err)
	}

	store.summary = &cloudharness.CompactionSummary{
		Summary:   "summary of 1..3",
		UpToOrder: 3,
	}
	store.appendText("m5", cloudharness.AssistantMessage{Text: "msg-5"})
	store.resetCounters()

	compacted, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if cache.Stats().CompactionSyncs != 1 || store.summaryCalls != 1 {
		t.Fatalf("expected compaction sync: stats=%+v summaryCalls=%d", cache.Stats(), store.summaryCalls)
	}
	if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 4 {
		t.Fatalf("expected compaction sync to reuse m4 from memory and fetch only >4: rangeCalls=%d start=%v", store.rangeCalls, store.lastRangeStart)
	}
	wantCompacted := []cloudharness.Message{
		db.HarnessSummaryMessage("summary of 1..3"),
		cloudharness.UserMessage{Text: "msg-4"},
		cloudharness.AssistantMessage{Text: "msg-5"},
	}
	if !reflect.DeepEqual(compacted.Messages, wantCompacted) || compacted.SummaryUpTo == nil || *compacted.SummaryUpTo != 3 {
		t.Fatalf("compacted messages = %+v, summaryUpTo = %v", compacted.Messages, compacted.SummaryUpTo)
	}

	store.resetCounters()
	if hasRecent, err := compacted.HasMessageID(ctx, store, threadID, "m4"); err != nil || !hasRecent || store.hasMessageCalls != 0 {
		t.Fatalf("post-compaction ID should hit memory: has=%t calls=%d err=%v", hasRecent, store.hasMessageCalls, err)
	}
	if hasOld, err := compacted.HasMessageID(ctx, store, threadID, "m1"); err != nil || !hasOld || store.hasMessageCalls != 1 {
		t.Fatalf("pre-compaction ID should fall back to store: has=%t calls=%d err=%v", hasOld, store.hasMessageCalls, err)
	}

	restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir})
	store.resetCounters()
	rehydrated, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if store.rangeCalls != 0 || store.summaryCalls != 0 || !reflect.DeepEqual(rehydrated.Messages, wantCompacted) {
		t.Fatalf("rehydrated compacted L2 issued store calls: range=%d sum=%d msgs=%+v", store.rangeCalls, store.summaryCalls, rehydrated.Messages)
	}

	store.messages = store.messages[:4]
	store.resetCounters()
	rolledBack, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(rolledBack.Messages) != 2 || restarted.Stats().ColdLoads != 1 {
		t.Fatalf("rollback self-heal did not rebuild: len=%d stats=%+v", len(rolledBack.Messages), restarted.Stats())
	}
}

func TestConversationCacheSubagentIsolationAndDiskBudgetEviction(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{
		DiskDir:      diskDir,
		DiskMaxBytes: 900,
		DiskMaxAge:   time.Hour,
	})

	sessionUUID := uuid.NewString()
	childThreadID := cloudharness.ThreadID(uuid.NewString())
	store := &fakeHistoryStore{}
	store.appendText("c1", cloudharness.UserMessage{Text: "child delegation"})
	loaded, err := cache.Load(ctx, store, sessionUUID, childThreadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Messages) != 1 {
		t.Fatalf("child load unexpected: len=%d", len(loaded.Messages))
	}

	restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir})
	store.resetCounters()
	rehydrated, err := restarted.Load(ctx, store, sessionUUID, childThreadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if store.rangeCalls != 0 || !reflect.DeepEqual(rehydrated.Messages, loaded.Messages) {
		t.Fatalf("rehydrated child queried range: range=%d msgs=%+v", store.rangeCalls, rehydrated.Messages)
	}

	oldPath := cache.disk.FilePath(string(childThreadID))
	for range 4 {
		time.Sleep(2 * time.Millisecond)
		otherSession := uuid.NewString()
		otherStore := &fakeHistoryStore{}
		otherStore.appendText("x1", cloudharness.UserMessage{Text: "large-disk-entry-0123456789abcdefghijklmnopqrstuvwxyz"})
		if _, err := cache.Load(ctx, otherStore, otherSession, cloudharness.ThreadID(otherSession), otherStore.watermark()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expected disk budget eviction to remove oldest jsonl file %s, stat err=%v", oldPath, err)
	}
}

func seedJSONLTestFixture(t *testing.T, count int, summaryUpTo int64) (string, string, cloudharness.ThreadID, *fakeHistoryStore, []cloudharness.Message, string) {
	t.Helper()
	diskDir := t.TempDir()
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)
	store := &fakeHistoryStore{}
	for i := 1; i <= count; i++ {
		if i%2 == 1 {
			store.appendText(fmt.Sprintf("m%d", i), cloudharness.UserMessage{Text: fmt.Sprintf("user-turn-%d", i)})
		} else {
			store.appendText(fmt.Sprintf("m%d", i), cloudharness.AssistantMessage{Text: fmt.Sprintf("assistant-reply-%d", i)})
		}
	}
	if summaryUpTo > 0 {
		store.summary = &cloudharness.CompactionSummary{
			Summary:   fmt.Sprintf("summary-up-to-%d", summaryUpTo),
			UpToOrder: summaryUpTo,
		}
	}
	loaded, err := cache.Load(t.Context(), store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	store.resetCounters()
	return diskDir, sessionUUID, threadID, store, loaded.Messages, cache.disk.FilePath(string(threadID))
}

func readJSONLLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSuffix(string(raw), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func verifyRepairedJSONLExactHit(t *testing.T, diskDir, sessionUUID string, threadID cloudharness.ThreadID, store *fakeHistoryStore, want []cloudharness.Message) {
	t.Helper()
	store.resetCounters()
	verifyCache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
	reloaded, err := verifyCache.Load(t.Context(), store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded.Messages, want) {
		t.Fatalf("reloaded messages mismatch: got %+v, want %+v", reloaded.Messages, want)
	}
	if store.rangeCalls != 0 || store.summaryCalls != 0 || verifyCache.Stats().ExactHits != 1 || verifyCache.Stats().L2Hydrations != 1 {
		t.Fatalf("repaired jsonl did not achieve 0-query exact hit on next restart: range=%d sum=%d stats=%+v", store.rangeCalls, store.summaryCalls, verifyCache.Stats())
	}
}

func TestConversationCachePartialJSONLDeletionMatrix(t *testing.T) {
	ctx := t.Context()

	t.Run("delete_tail_half_records", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 8, 0)
		lines := readJSONLLines(t, path)
		if len(lines) != 9 {
			t.Fatalf("expected header + 8 records, got %d lines", len(lines))
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines[:5], "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("recovered messages mismatch: %+v vs %+v", got.Messages, want)
		}
		if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 4 || store.lastRangeEnd == nil || *store.lastRangeEnd != 8 {
			t.Fatalf("expected delta query (4..8], got calls=%d start=%v end=%v", store.rangeCalls, store.lastRangeStart, store.lastRangeEnd)
		}
		last := restarted.Stats().LastLoad
		if last == nil || last.Source != "l2_jsonl" || last.SyncMode != "delta_sync" || last.ReusedMsgs != 4 || last.PGRowsFetched != 4 {
			t.Fatalf("unexpected last_load telemetry: %+v", last)
		}
		for i := 1; i <= 8; i++ {
			present, err := got.HasMessageID(ctx, store, threadID, fmt.Sprintf("m%d", i))
			if err != nil || !present || store.hasMessageCalls != 0 {
				t.Fatalf("HasMessageID(m%d) failed after delta recovery: present=%t calls=%d err=%v", i, present, store.hasMessageCalls, err)
			}
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_tail_and_strip_trailing_newline", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 6, 0)
		lines := readJSONLLines(t, path)
		if err := os.WriteFile(path, []byte(strings.Join(lines[:6], "\n")), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("recovered messages mismatch: %+v vs %+v", got.Messages, want)
		}
		if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 4 {
			t.Fatalf("unterminated line 5 should truncate to 4 and delta fetch (4..6]: calls=%d start=%v", store.rangeCalls, store.lastRangeStart)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_middle_line_sequence_gap", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 8, 0)
		lines := readJSONLLines(t, path)
		gapped := append([]string{}, lines[:4]...)
		gapped = append(gapped, lines[5:]...)
		if err := os.WriteFile(path, []byte(strings.Join(gapped, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("gapped jsonl recovery mismatch: %+v vs %+v", got.Messages, want)
		}
		if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 3 || store.lastRangeEnd == nil || *store.lastRangeEnd != 8 {
			t.Fatalf("expected gap at seq=4 to truncate after seq=3 and fetch (3..8]: calls=%d start=%v end=%v", store.rangeCalls, store.lastRangeStart, store.lastRangeEnd)
		}
		last := restarted.Stats().LastLoad
		if last == nil || last.Source != "l2_jsonl" || last.SyncMode != "delta_sync" || last.ReusedMsgs != 3 || last.PGRowsFetched != 5 {
			t.Fatalf("unexpected gapped last_load telemetry: %+v", last)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_first_record_after_header", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 6, 0)
		lines := readJSONLLines(t, path)
		withoutSeq1 := append([]string{lines[0]}, lines[2:]...)
		if err := os.WriteFile(path, []byte(strings.Join(withoutSeq1, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("missing seq=1 recovery mismatch: %+v vs %+v", got.Messages, want)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_all_records_keep_uncompacted_header", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 6, 0)
		lines := readJSONLLines(t, path)
		if err := os.WriteFile(path, []byte(lines[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("header-only recovery mismatch: %+v vs %+v", got.Messages, want)
		}
		last := restarted.Stats().LastLoad
		if last == nil || last.Source != "postgres" || last.ReusedMsgs != 0 || last.PGRowsFetched != 6 {
			t.Fatalf("header-only with 0 records should report postgres cold recovery: %+v", last)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_all_post_compaction_records_keep_compacted_header", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 8, 4)
		lines := readJSONLLines(t, path)
		if len(lines) != 5 {
			t.Fatalf("expected compacted header + 4 tail records, got %d", len(lines))
		}
		if err := os.WriteFile(path, []byte(lines[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("compacted header-only recovery mismatch: %+v vs %+v", got.Messages, want)
		}
		if store.summaryCalls != 0 || store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 4 {
			t.Fatalf("expected summary reused from jsonl header (0 summaryCalls) and delta (4..8]: sum=%d range=%d start=%v", store.summaryCalls, store.rangeCalls, store.lastRangeStart)
		}
		last := restarted.Stats().LastLoad
		if last == nil || last.Source != "l2_jsonl" || last.SyncMode != "delta_sync" || last.ReusedMsgs != 1 || last.PGRowsFetched != 4 {
			t.Fatalf("unexpected compacted header-only telemetry: %+v", last)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("delete_header_line_keep_only_records", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 6, 0)
		lines := readJSONLLines(t, path)
		if err := os.WriteFile(path, []byte(strings.Join(lines[1:], "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) || restarted.Stats().ColdLoads != 1 {
			t.Fatalf("missing-header recovery mismatch: msgs=%+v stats=%+v", got.Messages, restarted.Stats())
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("crlf_line_endings_with_corrupt_middle_record", func(t *testing.T) {
		diskDir, sessionUUID, threadID, store, want, path := seedJSONLTestFixture(t, 6, 0)
		lines := readJSONLLines(t, path)
		lines[4] = strings.Replace(lines[4], `"raw":`, `"raw":{corrupt`, 1)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\r\n")+"\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		restarted := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		got, err := restarted.Load(ctx, store, sessionUUID, threadID, store.watermark())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Messages, want) {
			t.Fatalf("CRLF corrupt-record recovery mismatch: %+v vs %+v", got.Messages, want)
		}
		if store.rangeCalls != 1 || store.lastRangeStart == nil || *store.lastRangeStart != 3 {
			t.Fatalf("expected CRLF truncation right after seq=3: calls=%d start=%v", store.rangeCalls, store.lastRangeStart)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, want)
	})

	t.Run("external_jsonl_line_deletion_while_l1_hot_heals_on_append_committed", func(t *testing.T) {
		diskDir := t.TempDir()
		liveCache := NewConversationCache(HistoryCacheOptions{DiskDir: diskDir, DiskCompression: jsonl.CompressionNone})
		sessionUUID := uuid.NewString()
		threadID := cloudharness.ThreadID(sessionUUID)
		store := &fakeHistoryStore{}
		for i := 1; i <= 6; i++ {
			store.appendText(fmt.Sprintf("m%d", i), cloudharness.UserMessage{Text: fmt.Sprintf("msg-%d", i)})
		}
		if _, err := liveCache.Load(ctx, store, sessionUUID, threadID, store.watermark()); err != nil {
			t.Fatal(err)
		}
		path := liveCache.disk.FilePath(string(threadID))
		lines := readJSONLLines(t, path)
		if err := os.WriteFile(path, []byte(strings.Join(lines[:4], "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		liveCache.AppendCommitted(sessionUUID, string(threadID), 6, []cloudharness.MessageWithID{
			{ID: "m7", Message: cloudharness.UserMessage{Text: "msg-7"}},
			{ID: "m8", Message: cloudharness.AssistantMessage{Text: "msg-8"}},
		})
		store.appendText("m7", cloudharness.UserMessage{Text: "msg-7"})
		store.appendText("m8", cloudharness.AssistantMessage{Text: "msg-8"})

		wantAll := make([]cloudharness.Message, 0, 8)
		for _, item := range store.messages {
			wantAll = append(wantAll, item.Message)
		}
		verifyRepairedJSONLExactHit(t, diskDir, sessionUUID, threadID, store, wantAll)
	})
}

type delayedHistoryRead struct {
	*fakeHistoryStore
	afterRead func()
}

func (s delayedHistoryRead) LoadSequencedHistoryRange(ctx context.Context, thread cloudharness.ThreadID, start, end *int64) ([]db.HarnessSequencedMessage, error) {
	rows, err := s.fakeHistoryStore.LoadSequencedHistoryRange(ctx, thread, start, end)
	s.afterRead()
	return rows, err
}

func TestHistoryEpochDelayedWarmup(t *testing.T) {
	session := uuid.NewString()
	thread := cloudharness.ThreadID(session)
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
	load := func(store *fakeHistoryStore, epoch uint64) LoadedThreadHistory {
		t.Helper()
		wm := store.watermark()
		wm.HistoryEpoch = epoch
		got, err := cache.Load(t.Context(), store, session, thread, wm)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	old, current := &fakeHistoryStore{}, &fakeHistoryStore{}
	old.appendText("old", cloudharness.UserMessage{Text: "old"})
	load(old, 1)
	old.appendText("discarded", cloudharness.UserMessage{Text: "discarded"})
	current.appendText("new", cloudharness.UserMessage{Text: "new"})
	slow := delayedHistoryRead{old, func() { load(current, 2) }}
	cache.SyncCommitted(t.Context(), slow, session, thread, 1)
	current.appendText("fresh", cloudharness.UserMessage{Text: "fresh"})
	got := load(current, 2)
	if !reflect.DeepEqual(got.Messages, []cloudharness.Message{current.messages[0].Message, current.messages[1].Message}) {
		t.Fatalf("late warmup polluted new history: %+v", got.Messages)
	}
}

func TestHistoryEpochDiskAndPeer(t *testing.T) {
	for _, compression := range []jsonl.Compression{jsonl.CompressionNone, jsonl.CompressionZstd} {
		t.Run(string(compression), func(t *testing.T) {
			session := uuid.NewString()
			thread := cloudharness.ThreadID(session)
			opts := HistoryCacheOptions{DiskDir: t.TempDir(), DiskCompression: compression}
			peer := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
			store := &fakeHistoryStore{}
			load := func(c *ConversationCache, epoch uint64) {
				t.Helper()
				wm := store.watermark()
				wm.HistoryEpoch = epoch
				got, err := c.Load(t.Context(), store, session, thread, wm)
				if err != nil || len(got.Messages) != len(store.messages) {
					t.Fatalf("history=%v err=%v", got.Messages, err)
				}
				for i, row := range store.messages {
					if !reflect.DeepEqual(got.Messages[i], row.Message) {
						t.Fatalf("stale row %d: %+v", i, got.Messages)
					}
				}
			}
			store.appendText("same", cloudharness.UserMessage{Text: "discarded"})
			load(NewConversationCache(opts), 0)
			store.messages = nil
			store.appendText("same", cloudharness.UserMessage{Text: "first"})
			load(NewConversationCache(opts), 1)
			load(peer, 1)
			store.resetCounters()
			load(NewConversationCache(opts), 1)
			if store.rangeCalls != 0 {
				t.Fatal("unchanged epoch missed disk cache")
			}
			store.messages = nil
			store.appendText("same", cloudharness.UserMessage{Text: "replacement"})
			load(NewConversationCache(opts), 2)
			store.appendText("tail", cloudharness.UserMessage{Text: "tail"})
			load(peer, 2)
			restarted := NewConversationCache(opts)
			load(restarted, 2)
			if restarted.Stats().DeltaSyncs != 1 {
				t.Fatal("same generation did not reuse prefix")
			}
		})
	}
}
