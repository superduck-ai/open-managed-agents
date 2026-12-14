package harnessworker

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tokenmeter"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type testImageAttachmentDB struct {
	mu      sync.Mutex
	records map[string]db.BrainImageAttachment
}

func (m *testImageAttachmentDB) GetBrainImageAttachment(_ context.Context, workspaceUUID, sessionUUID, digest string) (db.BrainImageAttachment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[workspaceUUID+"/"+sessionUUID+"/"+digest]
	if !ok {
		return db.BrainImageAttachment{}, db.ErrNotFound
	}
	return rec, nil
}

func (m *testImageAttachmentDB) PutBrainImageAttachment(_ context.Context, input db.BrainImageAttachment, upload func() error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.records == nil {
		m.records = make(map[string]db.BrainImageAttachment)
	}
	key := input.WorkspaceUUID + "/" + input.SessionUUID + "/" + input.SHA256
	if _, exists := m.records[key]; exists {
		return false, nil
	}
	if err := upload(); err != nil {
		return false, err
	}
	m.records[key] = input
	return true, nil
}

type countingMemoryObjectStore struct {
	mu        sync.Mutex
	bucket    string
	blobs     map[string][]byte
	openCalls map[string]int
}

func (m *countingMemoryObjectStore) Ensure(context.Context) error { return nil }
func (m *countingMemoryObjectStore) Name() string                 { return m.bucket }
func (m *countingMemoryObjectStore) Upload(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return storage.UploadResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.blobs == nil {
		m.blobs = make(map[string][]byte)
	}
	m.blobs[key] = data
	return storage.UploadResult{}, nil
}

func (m *countingMemoryObjectStore) Open(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.openCalls == nil {
		m.openCalls = make(map[string]int)
	}
	m.openCalls[key]++
	data, ok := m.blobs[key]
	if !ok {
		return storage.Object{}, storage.ErrNotFound
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
}

func (m *countingMemoryObjectStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, nil
}

func (m *countingMemoryObjectStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return nil
}

func (m *countingMemoryObjectStore) opens(key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.openCalls[key]
}

type memoryOffloadStateStore struct {
	mu      sync.Mutex
	offload map[cloudharness.ThreadID][]db.HarnessImageOffloadTarget
}

func (m *memoryOffloadStateStore) GetImageOffloads(_ context.Context, threadID cloudharness.ThreadID) ([]db.HarnessImageOffloadTarget, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	items := m.offload[threadID]
	out := make([]db.HarnessImageOffloadTarget, len(items))
	for i, item := range items {
		out[i] = db.HarnessImageOffloadTarget{
			MessageSeq:   item.MessageSeq,
			ImageIndexes: slices.Clone(item.ImageIndexes),
		}
	}
	return out, nil
}

func (m *memoryOffloadStateStore) RecordImageOffloads(_ context.Context, threadID cloudharness.ThreadID, targets []db.HarnessImageOffloadTarget) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.offload == nil {
		m.offload = make(map[cloudharness.ThreadID][]db.HarnessImageOffloadTarget)
	}
	bySeq := make(map[int64][]int)
	for _, existing := range m.offload[threadID] {
		bySeq[existing.MessageSeq] = append(bySeq[existing.MessageSeq], existing.ImageIndexes...)
	}
	for _, added := range targets {
		bySeq[added.MessageSeq] = append(bySeq[added.MessageSeq], added.ImageIndexes...)
	}
	seqs := make([]int64, 0, len(bySeq))
	for seq := range bySeq {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	merged := make([]db.HarnessImageOffloadTarget, 0, len(seqs))
	for _, seq := range seqs {
		idxs := bySeq[seq]
		slices.Sort(idxs)
		merged = append(merged, db.HarnessImageOffloadTarget{
			MessageSeq:   seq,
			ImageIndexes: slices.Compact(idxs),
		})
	}
	m.offload[threadID] = merged
	return nil
}

func (m *memoryOffloadStateStore) PruneImageOffloadsUpTo(_ context.Context, threadID cloudharness.ThreadID, upToSeq int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offload[threadID] = slices.DeleteFunc(m.offload[threadID], func(item db.HarnessImageOffloadTarget) bool {
		return item.MessageSeq <= upToSeq
	})
	return nil
}

func makeWorkerTestPNG(t *testing.T, width, height int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: seed, G: seed + 10, B: seed + 20, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDefaultWorkerLazyS3HydrationCacheQuantumAndSeqPersistence(t *testing.T) {
	var receivedImages int
	var receivedBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		receivedBody = string(raw)
		receivedImages = strings.Count(receivedBody, `"type":"image"`)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_s3\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-vision\",\"usage\":{\"input_tokens\":50,\"output_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"seen\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	attDB := &testImageAttachmentDB{}
	objects := &countingMemoryObjectStore{bucket: "oma-test"}
	seedStore := brainattachments.NewRemoteStore(attDB, objects, sessioncontract.HarnessToolMediaMaxBytes)
	scope := attachment.Scope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1"}

	imgOld, err := seedStore.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: makeWorkerTestPNG(t, 128, 128, 1), MediaType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	imgMid, err := seedStore.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: makeWorkerTestPNG(t, 128, 128, 2), MediaType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	imgNew, err := seedStore.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: makeWorkerTestPNG(t, 256, 256, 3), MediaType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	attStore := brainattachments.NewRemoteStore(attDB, objects, sessioncontract.HarnessToolMediaMaxBytes)

	catalog := llmproviders.NewCatalog([]db.LLMProvider{{
		Slug:       "anthropic",
		APIBackend: llmproviders.Messages,
		Models: db.LLMModels{{
			ID:              "claude-vision",
			ContextWindow:   new(128_000),
			MaxOutputTokens: new(4096),
			InputModalities: []string{"text", "image"},
			ImageInput:      &db.LLMImageInput{MaxImages: 1},
		}},
	}})
	selected, err := catalog.Lookup("anthropic/claude-vision")
	if err != nil {
		t.Fatal(err)
	}

	claim := db.HarnessTurnClaim{
		Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{
			OrganizationUUID: "org-1",
			WorkspaceUUID:    "ws-1",
			SessionUUID:      "sess-1",
			ThreadUUID:       "t-s3",
			UUID:             "turn-s3",
		}},
		CodeSession: db.CodeSession{ExternalID: "cs_s3", Model: "anthropic/claude-vision"},
	}
	cfg := modelConfig{
		id:              "anthropic/claude-vision",
		prompt:          "Inspect.",
		maxOutputTokens: 4096,
		contextWindow:   128_000,
		selected:        &selected,
	}

	history := []cloudharness.Message{
		cloudharness.UserMessage{
			Blocks: []cloudharness.UserContentBlock{
				{Type: "text", Text: "old"},
				{Type: "image", MediaType: "image/png", AttachmentSHA256: imgOld.Ref.SHA256, SizeBytes: imgOld.Ref.Bytes, Width: imgOld.Ref.Width, Height: imgOld.Ref.Height},
			},
		},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_1", Name: "Read", Arguments: `{}`}}},
		cloudharness.ToolResult{
			CallID: "call_1",
			Text:   "mid",
			Media:  []cloudharness.ToolMedia{{MediaType: "image/png", AttachmentSHA256: imgMid.Ref.SHA256, SizeBytes: imgMid.Ref.Bytes, Width: imgMid.Ref.Width, Height: imgMid.Ref.Height}},
		},
		cloudharness.AssistantMessage{Calls: []cloudharness.ToolCall{{ID: "call_2", Name: "Read", Arguments: `{}`}}},
		cloudharness.ToolResult{
			CallID: "call_2",
			Text:   "new",
			Media:  []cloudharness.ToolMedia{{MediaType: "image/png", AttachmentSHA256: imgNew.Ref.SHA256, SizeBytes: imgNew.Ref.Bytes, Width: imgNew.Ref.Width, Height: imgNew.Ref.Height}},
		},
	}
	loadedSeqs := []int64{10, 11, 12, 13, 14}
	offloadStore := &memoryOffloadStateStore{}

	worker1, _ := newDirectTestWorker(server.URL)
	worker1.imageStore = attStore
	worker1.fileImageCache = attremote.NewByteCache[cachedImageValue](attachment.DefaultCacheMaxBytes)

	stepCtx := withStepScope(t.Context(), stepScope{
		claim:        claim,
		model:        cfg,
		offloadStore: offloadStore,
		loadedSeqs:   loadedSeqs,
	})
	input := cloudharness.StepInput{
		DedupID: "evt_new",
		Message: cloudharness.InputMessage{GroupID: "t-s3", Content: history[4].(cloudharness.ToolResult)},
	}
	msg, committed, err := worker1.runModelStep(stepCtx, modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{input},
	})
	if err != nil || !committed || msg.TextContent("\n") != "seen" {
		t.Fatalf("runModelStep 1 = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if receivedImages != 1 || !strings.Contains(receivedBody, imageoffload.DefaultPlaceholder) {
		t.Fatalf("receivedImages=%d body=%s, want 1 retained image + placeholder", receivedImages, receivedBody)
	}
	if got := objects.opens(brainattachments.ObjectKey("ws-1", "sess-1", imgOld.Ref.SHA256)); got != 0 {
		t.Fatalf("offloaded user image S3 opens = %d, want 0", got)
	}
	if got := objects.opens(brainattachments.ObjectKey("ws-1", "sess-1", imgMid.Ref.SHA256)); got != 0 {
		t.Fatalf("offloaded tool image S3 opens = %d, want 0", got)
	}
	if got := objects.opens(brainattachments.ObjectKey("ws-1", "sess-1", imgNew.Ref.SHA256)); got != 1 {
		t.Fatalf("retained tool image S3 opens = %d, want 1", got)
	}

	msg, committed, err = worker1.runModelStep(stepCtx, modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{input},
	})
	if err != nil || !committed || msg.TextContent("\n") != "seen" {
		t.Fatalf("runModelStep 2 = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if got := objects.opens(brainattachments.ObjectKey("ws-1", "sess-1", imgNew.Ref.SHA256)); got != 1 {
		t.Fatalf("LRU cache should avoid second S3 open, got %d", got)
	}

	persisted, err := offloadStore.GetImageOffloads(t.Context(), "t-s3")
	if err != nil || len(persisted) != 2 || persisted[0].MessageSeq != 10 || persisted[1].MessageSeq != 12 {
		t.Fatalf("persisted offloads = %+v, err=%v, want seqs [10, 12]", persisted, err)
	}

	worker2, _ := newDirectTestWorker(server.URL)
	worker2.imageStore = attStore
	worker2.fileImageCache = attremote.NewByteCache[cachedImageValue](attachment.DefaultCacheMaxBytes)
	shiftedHistory := append([]cloudharness.Message{cloudharness.UserMessage{Text: "shifted prefix"}}, history...)
	shiftedSeqs := append([]int64{9}, loadedSeqs...)
	worker2.hydrateImageOffloads(t.Context(), offloadStore, "t-s3", nil, shiftedSeqs)

	pipeline2, err := worker2.stepPipeline()
	if err != nil {
		t.Fatal(err)
	}
	projected, err := pipeline2.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: "t-s3", ModelID: cfg.id}, shiftedHistory)
	if err != nil {
		t.Fatal(err)
	}
	if !projected[1].(cloudharness.UserMessage).Blocks[1].Offloaded || !projected[3].(cloudharness.ToolResult).Media[0].Offloaded {
		t.Fatalf("failover worker2 did not replay seq-keyed offloads onto shifted indexes: %+v / %+v", projected[1], projected[3])
	}
	if projected[5].(cloudharness.ToolResult).Media[0].Offloaded {
		t.Fatalf("retained image at seq 14 should remain non-offloaded")
	}

	if err := offloadStore.PruneImageOffloadsUpTo(t.Context(), "t-s3", 10); err != nil {
		t.Fatal(err)
	}
	remaining, err := offloadStore.GetImageOffloads(t.Context(), "t-s3")
	if err != nil || len(remaining) != 1 || remaining[0].MessageSeq != 12 {
		t.Fatalf("after prune upTo=10, remaining = %+v, want seq 12 only", remaining)
	}
}

func TestDefaultWorkerQuantumOffloadAndTextOnlyModelAndPixelMetering(t *testing.T) {
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{
		Slug:       "anthropic",
		APIBackend: llmproviders.Messages,
		Models: db.LLMModels{
			{
				ID:              "claude-vision-20",
				ContextWindow:   new(128_000),
				InputModalities: []string{"text", "image"},
				ImageInput:      &db.LLMImageInput{MaxImages: 20},
			},
			{
				ID:              "claude-text-only",
				ContextWindow:   new(128_000),
				InputModalities: []string{"text"},
			},
		},
	}})
	visionSelected, err := catalog.Lookup("anthropic/claude-vision-20")
	if err != nil {
		t.Fatal(err)
	}
	visionCfg := modelConfig{id: "anthropic/claude-vision-20", selected: &visionSelected}
	blocks := make([]cloudharness.UserContentBlock, 21)
	for i := range blocks {
		blocks[i] = cloudharness.UserContentBlock{Type: "image", MediaType: "image/png", SizeBytes: 1024}
	}
	err = checkImageRequestBudget(visionCfg, cloudharness.AssembledPrompt{}, []cloudharness.Message{
		cloudharness.UserMessage{Blocks: blocks},
	})
	var reqErr *imageoffload.RequiredError
	if !isImageOffloadRequired(err, &reqErr) || reqErr.OffloadImages != defaultImageOffloadCountQuantum {
		t.Fatalf("quantum offload err = %v, want OffloadImages=%d", err, defaultImageOffloadCountQuantum)
	}

	meter := tokenmeter.New(tokenmeter.Options{
		ResolvePricing: func(context.Context, tokenmeter.RouteTarget) tokenmeter.RoutePricing {
			return tokenmeter.RoutePricing{Images: imageRequestPricingForModel(visionCfg)}
		},
	})
	bigImgMsg := cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
		{Type: "image", MediaType: "image/png", Width: 2000, Height: 1000},
	}}
	smallImgMsg := cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
		{Type: "image", MediaType: "image/png", Width: 16, Height: 16},
	}}
	offloadedMsg := cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
		{Type: "image", MediaType: "image/png", Width: 2000, Height: 1000, Offloaded: true},
	}}
	measured, err := meter.Measure(t.Context(), tokenmeter.MeasureRequest{
		History: []cloudharness.Message{bigImgMsg, smallImgMsg, offloadedMsg},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bigTok, smallTok, offTok := measured.Nodes[0].Tokens, measured.Nodes[1].Tokens, measured.Nodes[2].Tokens; !(bigTok > 3000 && smallTok < 200 && offTok < smallTok) {
		t.Fatalf("pixel metering unexpected: big=%d small=%d offloaded=%d", bigTok, smallTok, offTok)
	}

	var receivedBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		receivedBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_txt\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-text-only\",\"usage\":{\"input_tokens\":20,\"output_tokens\":4}}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"text-only ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	textSelected, err := catalog.Lookup("anthropic/claude-text-only")
	if err != nil {
		t.Fatal(err)
	}
	textCfg := modelConfig{id: "anthropic/claude-text-only", prompt: "Answer.", maxOutputTokens: 4096, contextWindow: 128_000, selected: &textSelected}
	objects := &countingMemoryObjectStore{bucket: "oma-test"}
	attStore := brainattachments.NewRemoteStore(&testImageAttachmentDB{}, objects, sessioncontract.HarnessToolMediaMaxBytes)
	worker, _ := newDirectTestWorker(server.URL)
	worker.imageStore = attStore
	offloadStore := &memoryOffloadStateStore{}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{WorkspaceUUID: "ws-1", SessionUUID: "sess-1", ThreadUUID: "t-txt", UUID: "turn-txt"}},
		CodeSession: db.CodeSession{ExternalID: "cs_txt", Model: "anthropic/claude-text-only"},
	}
	imgHistory := []cloudharness.Message{
		cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
			{Type: "image", MediaType: "image/png", AttachmentSHA256: strings.Repeat("a", 64), SizeBytes: 2048},
		}},
	}
	stepCtx := withStepScope(t.Context(), stepScope{claim: claim, model: textCfg, offloadStore: offloadStore, loadedSeqs: []int64{1}})
	msg, committed, err := worker.runModelStep(stepCtx, modelStepRequest{
		claim:   claim,
		config:  textCfg,
		history: imgHistory,
		inputs:  []cloudharness.StepInput{{DedupID: "evt_txt", Message: cloudharness.InputMessage{GroupID: "t-txt", Content: imgHistory[0].(cloudharness.UserMessage)}}},
	})
	if err != nil || !committed || msg.TextContent("\n") != "text-only ok" {
		t.Fatalf("text-only runModelStep = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if strings.Contains(receivedBody, `"type":"image"`) || !strings.Contains(receivedBody, imageoffload.DefaultTextOnlyPlaceholder) {
		t.Fatalf("text-only model body unexpected: %s", receivedBody)
	}
	if len(objects.openCalls) != 0 {
		t.Fatalf("text-only model should not open S3 objects: %+v", objects.openCalls)
	}
	if persisted, _ := offloadStore.GetImageOffloads(t.Context(), "t-txt"); len(persisted) != 0 {
		t.Fatalf("text-only model should not record permanent image offloads: %+v", persisted)
	}
	if decisions := worker.compaction.imageOffload.Decisions("t-txt"); len(decisions) != 0 {
		t.Fatalf("text-only model should not record in-memory image offloads: %+v", decisions)
	}

	headroom := 0
	maxTok := 500
	if _, err := worker.WithCompactionConfig(compactionbasic.Config{
		PolicyConfig: compactionbasic.PolicyConfig{
			HeadroomTokens: &headroom,
			MaxTokens:      &maxTok,
		},
	}); err != nil {
		t.Fatal(err)
	}
	worker.compaction.imageOffload.ReplaceRecorded("t-pre-order", []imageoffload.Decision{{
		Targets: []imageoffload.Target{{MessageIndex: 0, ImageIndexes: []int{0}}},
	}})
	pipeline, err := worker.stepPipeline()
	if err != nil {
		t.Fatal(err)
	}
	preHistory := []cloudharness.Message{
		cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
			{Type: "text", Text: "short"},
			{Type: "image", MediaType: "image/png", Width: 2000, Height: 2000},
		}},
		cloudharness.AssistantMessage{Text: "ok"},
	}
	preDecision, err := pipeline.PrepareStep(withStepScope(t.Context(), stepScope{claim: claim, model: visionCfg}), cloudharness.PrepareStepInput{
		ThreadID:      "t-pre-order",
		ModelID:       visionCfg.id,
		ContextWindow: 1000,
		History:       preHistory,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(preDecision.History) != 2 || !preDecision.History[0].(cloudharness.UserMessage).Blocks[1].Offloaded {
		t.Fatalf("pre-step should see offloaded image and avoid phantom compaction: %+v", preDecision.History)
	}
}
