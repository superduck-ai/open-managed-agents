package harnessworker

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestReviewMultiBlockAssistantMessageMatchesServerCommittedHistory(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []struct {
			name string
			data string
		}{
			{"message_start", `{"type":"message_start","message":{"id":"msg_2blocks","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":4,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first paragraph"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"second paragraph"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":1}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
		}
	})
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()

	worker, starter := newDirectTestWorker(httpServer.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-1"}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	cfg, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	userMsg := cloudharness.UserMessage{Text: "Write two blocks"}
	input := cloudharness.StepInput{DedupID: "u1", Message: cloudharness.InputMessage{GroupID: "thread-1", Content: userMsg}}
	gotAssistant, committed, err := worker.runModelStreamWithResult(t.Context(), claim, cfg, nil, []cloudharness.Message{userMsg}, []cloudharness.StepInput{input}, nil)
	var serverFinal *codesessions.HarnessModelFinal
	for _, frame := range starter.latestFrames() {
		if frame.Type == codesessions.HarnessModelFinish {
			serverFinal = frame.Result
		}
	}
	if err != nil || !committed || serverFinal == nil {
		t.Fatalf("runModelStreamWithResult err=%v committed=%t serverFinal=%v", err, committed, serverFinal)
	}

	serverStored := cloudharness.NewAssistantMessage(serverFinal.AssistantBlocks)
	if !reflect.DeepEqual(gotAssistant, serverStored) {
		t.Fatalf("worker cached assistant message = %#v, want server-committed %#v", gotAssistant, serverStored)
	}

	cache := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)
	store := &fakeHistoryStore{exists: true}
	if _, err := cache.Load(t.Context(), store, sessionUUID, threadID, store.watermark()); err != nil {
		t.Fatal(err)
	}
	store.appendText("u1", userMsg)
	store.appendText("transition:"+sessionUUID+":1:0", serverStored)
	cache.SyncCommitted(t.Context(), store, sessionUUID, threadID, 0)

	store.resetCounters()
	nextLoad, err := cache.Load(t.Context(), store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if store.rangeCalls != 0 || len(nextLoad.Messages) != 2 || !reflect.DeepEqual(nextLoad.Messages[1], serverStored) {
		t.Fatalf("SyncCommitted exact_hit mismatch: rangeCalls=%d msgs=%#v", store.rangeCalls, nextLoad.Messages)
	}
}

func TestReviewConcurrentAppendCommittedNoDataRace(t *testing.T) {
	ctx := t.Context()
	cache := NewConversationCache(HistoryCacheOptions{
		DiskDir:        t.TempDir(),
		MemoryMaxBytes: 8 << 10,
	})
	const workers = 8
	sessions := make([]string, workers)
	for i := range workers {
		sid := uuid.NewString()
		sessions[i] = sid
		store := &fakeHistoryStore{}
		store.appendText("m1", cloudharness.UserMessage{Text: "seed-" + sid})
		if _, err := cache.Load(ctx, store, sid, cloudharness.ThreadID(sid), store.watermark()); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for i := range workers {
		sid := sessions[i]
		wg.Go(func() {
			for seq := int64(1); seq <= 40; seq++ {
				cache.AppendCommitted(sid, sid, seq, []cloudharness.MessageWithID{
					{
						ID:      fmt.Sprintf("m-%d", seq+1),
						Message: cloudharness.AssistantMessage{Text: strings.Repeat("x", 64)},
					},
				})
				_ = cache.Stats()
			}
		})
	}
	wg.Wait()
}

func TestReviewSameSeqCompactionSummaryUpdateRefreshesCache(t *testing.T) {
	ctx := t.Context()
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)

	store := &fakeHistoryStore{}
	store.appendText("m1", cloudharness.UserMessage{Text: "u1"})
	store.appendText("m2", cloudharness.AssistantMessage{Text: "a1"})
	store.appendText("m3", cloudharness.UserMessage{Text: "u2"})
	store.appendText("m4", cloudharness.AssistantMessage{Text: "a2"})
	store.summary = &cloudharness.CompactionSummary{UpToOrder: 3, Summary: "old summary"}

	firstLoad, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(firstLoad.Messages) != 2 || !reflect.DeepEqual(firstLoad.Messages[0], db.HarnessSummaryMessage("old summary")) {
		t.Fatalf("initial compacted load = %+v", firstLoad.Messages)
	}

	store.summary = &cloudharness.CompactionSummary{UpToOrder: 3, Summary: "new summary"}
	secondLoad, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark())
	if err != nil {
		t.Fatal(err)
	}
	if len(secondLoad.Messages) != 2 || !reflect.DeepEqual(secondLoad.Messages[0], db.HarnessSummaryMessage("new summary")) {
		t.Fatalf("updated summary at same up_to_seq returned stale summary: %+v", secondLoad.Messages)
	}
}

func TestReviewSingleOversizedThreadRespectsDiskBudget(t *testing.T) {
	ctx := t.Context()
	diskDir := t.TempDir()
	const budget = 1024
	cache := NewConversationCache(HistoryCacheOptions{
		DiskDir:         diskDir,
		DiskMaxBytes:    budget,
		DiskCompression: jsonl.CompressionNone,
	})
	sessionUUID := uuid.NewString()
	threadID := cloudharness.ThreadID(sessionUUID)

	store := &fakeHistoryStore{}
	for i := 1; i <= 8; i++ {
		store.appendText(fmt.Sprintf("m%d", i), cloudharness.UserMessage{Text: strings.Repeat("payload-", 64)})
	}
	if _, err := cache.Load(ctx, store, sessionUUID, threadID, store.watermark()); err != nil {
		t.Fatal(err)
	}

	var actualDiskBytes int64
	if err := filepath.WalkDir(diskDir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || (!strings.HasSuffix(d.Name(), ".jsonl") && !strings.HasSuffix(d.Name(), ".jsonl.zstd")) {
			return walkErr
		}
		info, statErr := d.Info()
		if statErr == nil {
			actualDiskBytes += info.Size()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cache.Stats().DiskBytes > budget || actualDiskBytes > budget {
		t.Fatalf("single oversized thread exceeded L2 disk budget %d: stats.DiskBytes=%d actualDiskBytes=%d", budget, cache.Stats().DiskBytes, actualDiskBytes)
	}

	growSession := uuid.NewString()
	growThread := cloudharness.ThreadID(growSession)
	growStore := &fakeHistoryStore{}
	growStore.appendText("g1", cloudharness.UserMessage{Text: "small"})
	if _, err := cache.Load(ctx, growStore, growSession, growThread, growStore.watermark()); err != nil {
		t.Fatal(err)
	}
	if cache.Stats().DiskEntries != 1 {
		t.Fatalf("expected small thread to be stored on disk, got entries=%d", cache.Stats().DiskEntries)
	}
	cache.AppendCommitted(growSession, string(growThread), 1, []cloudharness.MessageWithID{
		{ID: "g2", Message: cloudharness.AssistantMessage{Text: strings.Repeat("oversize-", 200)}},
	})
	if cache.Stats().DiskBytes > budget || cache.Stats().DiskEntries != 0 {
		t.Fatalf("oversized append should remove existing disk copy: entries=%d bytes=%d", cache.Stats().DiskEntries, cache.Stats().DiskBytes)
	}
}
