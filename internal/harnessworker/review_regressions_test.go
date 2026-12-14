package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestReviewLegacyUnshardedDeliveriesConsumedAfterUpgrade(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}

	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	for _, spec := range []struct {
		stream   string
		prefix   string
		consumer string
	}{
		{TurnsStreamName, turnsSubjectPrefix, TurnsConsumerName},
		{ResumesStreamName, resumesSubjectPrefix, ResumesConsumerName},
	} {
		if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name: spec.stream, Subjects: []string{spec.prefix + ">"}, Retention: jetstream.WorkQueuePolicy,
			Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Replicas: 1,
			MaxBytes: 64 << 20, MaxMsgSize: maxDeliveryMessageSize, Duplicates: time.Hour,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := js.CreateOrUpdateConsumer(ctx, spec.stream, jetstream.ConsumerConfig{
			Durable: spec.consumer, FilterSubject: spec.prefix + ">", AckPolicy: jetstream.AckExplicitPolicy,
			AckWait: 45 * time.Second, MaxRequestBatch: 1, MaxDeliver: -1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	preUpgradeTurn := testDeliveryRef()
	preTurnPayload, err := marshalJSONPayload(deliveryEnvelope{
		Version: deliveryVersion,
		Turn:    preUpgradeTurn,
		Kind:    userInputKind,
		Input:   &textInput{GroupID: cloudharness.ThreadID(preUpgradeTurn.ThreadUUID), Text: "pre-upgrade turn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyTurnSubj := turnsSubjectPrefix + preUpgradeTurn.SessionUUID + "." + preUpgradeTurn.ThreadUUID
	if _, err := js.Publish(ctx, legacyTurnSubj, preTurnPayload, jetstream.WithMsgID(preUpgradeTurn.UUID)); err != nil {
		t.Fatal(err)
	}

	preUpgradeResume := testDeliveryRef()
	preResumePayload, err := marshalJSONPayload(deliveryEnvelope{
		Version: deliveryVersion,
		Turn:    preUpgradeResume,
		Kind:    toolResultKind,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyResumeSubj := resumesSubjectPrefix + preUpgradeResume.SessionUUID + "." + preUpgradeResume.ThreadUUID
	if _, err := js.Publish(ctx, legacyResumeSubj, preResumePayload, jetstream.WithMsgID(toolResultKind+":"+preUpgradeResume.UUID)); err != nil {
		t.Fatal(err)
	}

	if _, err := Provision(ctx, conn, 1); err != nil {
		t.Fatal(err)
	}

	rollingTurn := testDeliveryRef()
	rollingPayload, err := marshalJSONPayload(deliveryEnvelope{
		Version: deliveryVersion,
		Turn:    rollingTurn,
		Kind:    userInputKind,
		Input:   &textInput{GroupID: cloudharness.ThreadID(rollingTurn.ThreadUUID), Text: "rolling old-publisher turn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rollingLegacySubj := turnsSubjectPrefix + rollingTurn.SessionUUID + "." + rollingTurn.ThreadUUID
	if _, err := js.Publish(ctx, rollingLegacySubj, rollingPayload, jetstream.WithMsgID(rollingTurn.UUID)); err != nil {
		t.Fatal(err)
	}

	wConn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wConn.Close)
	wQueue, err := Bind(ctx, wConn)
	if err != nil {
		t.Fatal(err)
	}

	received := make(chan string, 8)
	wCtx, wCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	worker := New(nil, wQueue, slog.New(slog.DiscardHandler)).WithWorkerID("worker-upgrade-1")
	go func() {
		defer close(done)
		worker.consume(wCtx, 100*time.Millisecond, func(c context.Context, _ int, msg jetstream.Msg) {
			env, decErr := decodeDelivery(msg.Data())
			if decErr == nil {
				_ = msg.DoubleAck(c)
				received <- env.Turn.UUID
			}
		})
	}()
	defer func() {
		wCancel()
		<-done
	}()

	wantIDs := map[string]bool{
		preUpgradeTurn.UUID:   false,
		preUpgradeResume.UUID: false,
		rollingTurn.UUID:      false,
	}
	deadline := time.After(2 * time.Second)
	for remaining := len(wantIDs); remaining > 0; {
		select {
		case gotID := <-received:
			if seen, ok := wantIDs[gotID]; ok && !seen {
				wantIDs[gotID] = true
				remaining--
			}
		case <-deadline:
			turnsStream, _ := js.Stream(ctx, TurnsStreamName)
			turnsInfo, _ := turnsStream.Info(ctx)
			t.Fatalf("legacy messages left unconsumed after upgrade: received=%v turnsStreamMsgs=%d", wantIDs, turnsInfo.State.Msgs)
		}
	}
}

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

type flakyFirstPutKV struct {
	jetstream.KeyValue
	failedOnce atomic.Bool
}

func (f *flakyFirstPutKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	if f.failedOnce.CompareAndSwap(false, true) {
		return 0, errors.New("transient NATS KV put failure")
	}
	return f.KeyValue.Put(ctx, key, value)
}

func TestReviewInitialKVRegistrationFailureRecoversAndConverges(t *testing.T) {
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}

	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	kv, err := provisionWorkersKV(ctx, js, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kv.Put(ctx, "worker-2", []byte("1")); err != nil {
		t.Fatal(err)
	}

	flaky := &flakyFirstPutKV{KeyValue: kv}
	var mu sync.Mutex
	var history [][]int
	watchCtx, cancelWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchShardOwnership(watchCtx, flaky, "worker-1", slog.New(slog.DiscardHandler), func(owned []int) {
			mu.Lock()
			history = append(history, slices.Clone(owned))
			mu.Unlock()
		})
	}()
	defer func() {
		cancelWatch()
		<-done
	}()

	wantConverged := ComputeOwnedShards("worker-1", []string{"worker-1", "worker-2"})
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		mu.Lock()
		var latest []int
		if len(history) > 0 {
			latest = history[len(history)-1]
		}
		mu.Unlock()
		if slices.Equal(latest, wantConverged) {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("worker-1 stuck after initial KV Put failure; latest owned shards = %v (len=%d), want %v (len=%d)", latest, len(latest), wantConverged, len(wantConverged))
		case <-ticker.C:
		}
	}
}
