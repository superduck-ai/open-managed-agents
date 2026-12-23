package harnessworker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

type memoryStepStateStore struct {
	mu     sync.Mutex
	reads  int
	states map[cloudharness.ThreadID]db.HarnessStepState
}

func (s *memoryStepStateStore) GetStepState(_ context.Context, threadID cloudharness.ThreadID) (db.HarnessStepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	item := s.states[threadID]
	out := db.HarnessStepState{}
	if item.TokenAnchor != nil {
		copied := *item.TokenAnchor
		out.TokenAnchor = &copied
	}
	return out, nil
}

func (s *memoryStepStateStore) setAnchor(threadID cloudharness.ThreadID, anchor *db.HarnessTokenAnchor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = make(map[cloudharness.ThreadID]db.HarnessStepState)
	}
	item := s.states[threadID]
	if anchor == nil || anchor.EnvelopeDigest == "" {
		item.TokenAnchor = nil
	} else {
		copied := *anchor
		item.TokenAnchor = &copied
	}
	s.states[threadID] = item
}

func (s *memoryStepStateStore) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func writeTestMessagesSSEWithUsage(w http.ResponseWriter, text string, inputTokens, outputTokens int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	encodedText, _ := json.Marshal(text)
	for _, event := range []struct {
		name string
		data string
	}{
		{"message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_u","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":%d,"output_tokens":0}}}`, inputTokens)},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, encodedText)},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":%d}}`, outputTokens)},
		{"message_stop", `{"type":"message_stop"}`},
	} {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
	}
}

func TestWorkerTokenAnchorPersistsAcrossFailoverAndTriggersPreStepCompaction(t *testing.T) {
	var summaryCalls atomic.Int32
	var mainCalls atomic.Int32
	var secondMainBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawMsgs, _ := json.Marshal(payload.Messages)
		bodyText := string(rawMsgs)
		if strings.Contains(bodyText, "CONTEXT CHECKPOINT COMPACTION") {
			summaryCalls.Add(1)
			writeTestMessagesSSEWithUsage(w, "anchored checkpoint summary", 100, 15)
			return
		}
		callNum := mainCalls.Add(1)
		if callNum == 1 {
			writeTestMessagesSSEWithUsage(w, "step one answer", 55_000, 1_000)
			return
		}
		secondMainBody = bodyText
		writeTestMessagesSSEWithUsage(w, "step two answer", 2_000, 20)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	stepStateStore := &memoryStepStateStore{}
	cfg := modelConfig{
		id:              "test",
		apiBackend:      llmproviders.Messages,
		prompt:          "Work.",
		maxOutputTokens: 4096,
		contextWindow:   128_000,
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-anchor-1", SessionUUID: "t-anchor"}},
		CodeSession: db.CodeSession{ExternalID: "cs_anchor", Model: "test"},
	}

	headroom := 65_536
	maxTok := 4096
	retainTokens := 500
	newAnchorWorker := func() (Worker, *recordingTurnStarter) {
		w, starter := newDirectTestWorker(server.URL)
		w.turnStarter = &recordingCompactionStarter{recordingTurnStarter: starter}
		if _, err := w.WithCompactionConfig(compactionbasic.Config{
			PolicyConfig: compactionbasic.PolicyConfig{
				HeadroomTokens: &headroom,
				MaxTokens:      &maxTok,
				RetainTokens:   &retainTokens,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return w, starter
	}

	worker1, starter1 := newAnchorWorker()
	step1History := []cloudharness.Message{
		cloudharness.UserMessage{Text: strings.Repeat("short cjk context ", 350)},
	}
	step1, err := worker1.newStepExecution(t.Context(), stepParams{
		claim: claim,
		model: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, committed, err := worker1.runModelStep(t.Context(), modelStepRequest{
		step:    step1,
		claim:   claim,
		config:  cfg,
		history: step1History,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_1",
			Message: cloudharness.InputMessage{GroupID: "t-anchor", Content: step1History[0].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("step 1 failed: committed=%t err=%v", committed, err)
	}
	frames1 := starter1.latestFrames()
	final1 := frames1[len(frames1)-1].Result
	if final1 == nil || final1.TokenAnchor == nil || !final1.TokenAnchor.HasUsage || final1.TokenAnchor.InputTokens != 55_000 || final1.TokenAnchor.OutputTokens != 1_000 {
		t.Fatalf("commit frame token anchor = %+v, want input=55000 output=1000 piggybacked on commit", final1)
	}
	stepStateStore.setAnchor("t-anchor", final1.TokenAnchor)

	worker2, _ := newAnchorWorker()
	step2History := []cloudharness.Message{
		step1History[0], cloudharness.TextAssistantMessage("step one answer"), cloudharness.UserMessage{Text: strings.Repeat("delta ", 2000)},
	}
	step2, err := worker2.newStepExecution(t.Context(), stepParams{
		loadedSeqs:     []int64{1, 2},
		claim:          claim,
		model:          cfg,
		stepStateStore: stepStateStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := stepStateStore.readCount(); got != 1 {
		t.Fatalf("hydrateStepState DB reads = %d, want 1 combined read", got)
	}
	if _, committed, err := worker2.runModelStep(t.Context(), modelStepRequest{
		step:    step2,
		claim:   claim,
		config:  cfg,
		history: step2History,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_2",
			Message: cloudharness.InputMessage{GroupID: "t-anchor", Content: step2History[2].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("step 2 failed: committed=%t err=%v", committed, err)
	}
	if summaryCalls.Load() != 1 {
		t.Fatalf("summaryCalls = %d, want 1 (hydrated usage anchor 56000 + delta should cross 58368 headroom threshold)", summaryCalls.Load())
	}
	if !strings.Contains(secondMainBody, "anchored checkpoint summary") {
		t.Fatalf("expected compacted summary in step 2 request: %s", secondMainBody)
	}

	worker3, _ := newAnchorWorker()
	switchedCfg := cfg
	switchedCfg.id = "different-model"
	switchedStep, err := worker3.newStepExecution(t.Context(), stepParams{
		claim:          claim,
		model:          switchedCfg,
		stepStateStore: stepStateStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, committed, err := worker3.runModelStep(t.Context(), modelStepRequest{
		step:    switchedStep,
		claim:   claim,
		config:  switchedCfg,
		history: step2History,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_3",
			Message: cloudharness.InputMessage{GroupID: "t-anchor", Content: step2History[2].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("model switch step failed: committed=%t err=%v", committed, err)
	}
	if summaryCalls.Load() != 1 {
		t.Fatalf("summaryCalls after model switch = %d, want 1 (model switch must invalidate prior usage anchor)", summaryCalls.Load())
	}
}

func TestWorkerTokenMeterCountsToolsSchemaAndDynamicModelImagePricing(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfake-image"))
	var summaryCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawMsgs, _ := json.Marshal(payload.Messages)
		if strings.Contains(string(rawMsgs), "CONTEXT CHECKPOINT COMPACTION") {
			summaryCalls.Add(1)
			writeTestMessagesSSEWithUsage(w, "compact", 50, 10)
			return
		}
		writeTestMessagesSSEWithUsage(w, "ok", 50, 10)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	catalog := llmproviders.NewCatalog([]db.LLMProvider{{
		Slug:       "anthropic",
		APIBackend: llmproviders.Messages,
		Models: db.LLMModels{
			{
				ID:            "high-vision",
				ContextWindow: new(12_000),
				ImageInput: &db.LLMImageInput{
					MaxImages:          10,
					TokensPerMegapixel: 8_000,
				},
			},
			{
				ID:              "text-only",
				ContextWindow:   new(12_000),
				InputModalities: []string{"text"},
			},
		},
	}})
	visionSelected, err := catalog.Lookup("anthropic/high-vision")
	if err != nil {
		t.Fatal(err)
	}
	textSelected, err := catalog.Lookup("anthropic/text-only")
	if err != nil {
		t.Fatal(err)
	}

	headroom := 1000
	maxTok := 1024
	retainTokens := 50
	newConfiguredWorker := func() Worker {
		w, starter := newDirectTestWorker(server.URL)
		w.turnStarter = &recordingCompactionStarter{recordingTurnStarter: starter}
		if _, err := w.WithCompactionConfig(compactionbasic.Config{
			PolicyConfig: compactionbasic.PolicyConfig{
				HeadroomTokens: &headroom,
				MaxTokens:      &maxTok,
				RetainTokens:   &retainTokens,
			},
		}); err != nil {
			t.Fatal(err)
		}
		return w
	}

	imageHistory := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: strings.Repeat("describe ", 40),
			Blocks: []cloudharness.UserContentBlock{
				{Type: "text", Text: strings.Repeat("describe ", 40)},
				{Type: "image", MediaType: "image/png", Data: pngB64, Width: 1000, Height: 1000},
				{Type: "image", MediaType: "image/png", Data: pngB64, Width: 1000, Height: 1000},
			},
		}, cloudharness.TextAssistantMessage(strings.Repeat("described ", 40)), cloudharness.UserMessage{Text: "tail question"},
	}

	textWorker := newConfiguredWorker()
	textCfg := modelConfig{
		id:              "anthropic/text-only",
		apiBackend:      llmproviders.Messages,
		prompt:          "Work.",
		maxOutputTokens: 1000,
		contextWindow:   12_000,
		selected:        &textSelected,
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-route", SessionUUID: "t-route"}},
		CodeSession: db.CodeSession{ExternalID: "cs_route", Model: "anthropic/text-only"},
	}
	if _, committed, err := textWorker.runModelStep(t.Context(), modelStepRequest{
		claim:   claim,
		config:  textCfg,
		history: imageHistory,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_txt",
			Message: cloudharness.InputMessage{GroupID: "t-route", Content: imageHistory[2].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("text-only step failed: committed=%t err=%v", committed, err)
	}
	if summaryCalls.Load() != 0 {
		t.Fatalf("text-only route should price images as placeholders and skip compaction, got %d summary calls", summaryCalls.Load())
	}

	visionWorker := newConfiguredWorker()
	visionCfg := modelConfig{
		id:              "anthropic/high-vision",
		apiBackend:      llmproviders.Messages,
		prompt:          "Work.",
		maxOutputTokens: 1000,
		contextWindow:   12_000,
		selected:        &visionSelected,
	}
	visionClaim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-vision", SessionUUID: "t-vision"}},
		CodeSession: db.CodeSession{ExternalID: "cs_vision", Model: "anthropic/high-vision"},
	}
	visionStep, err := visionWorker.newStepExecution(t.Context(), stepParams{claim: visionClaim, model: visionCfg, loadedSeqs: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, committed, err := visionWorker.runModelStep(t.Context(), modelStepRequest{
		step:    visionStep,
		claim:   visionClaim,
		config:  visionCfg,
		history: imageHistory,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_vis",
			Message: cloudharness.InputMessage{GroupID: "t-vision", Content: imageHistory[2].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("vision step failed: committed=%t err=%v", committed, err)
	}
	if summaryCalls.Load() != 1 {
		t.Fatalf("vision route with TokensPerMegapixel=8000 should trigger compaction, got %d summary calls", summaryCalls.Load())
	}

	toolsWorker := newConfiguredWorker()
	registry := cloudharness.NewToolRegistry()
	if err := registry.Register(cloudharness.ToolDefinition{
		Name:        "mega_tool",
		Description: strings.Repeat("schema documentation ", 1650),
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}); err != nil {
		t.Fatal(err)
	}
	toolStep := registry.Snapshot()
	smallHistory := []cloudharness.Message{
		cloudharness.UserMessage{Text: strings.Repeat("old user detail ", 150)}, cloudharness.TextAssistantMessage(strings.Repeat("old assistant detail ", 150)), cloudharness.UserMessage{Text: "next"},
	}
	toolsClaim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-tools", SessionUUID: "t-tools"}},
		CodeSession: db.CodeSession{ExternalID: "cs_tools", Model: "anthropic/text-only"},
	}
	toolsStep, err := toolsWorker.newStepExecution(t.Context(), stepParams{claim: toolsClaim, model: textCfg, loadedSeqs: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, committed, err := toolsWorker.runModelStep(t.Context(), modelStepRequest{
		step:     toolsStep,
		claim:    toolsClaim,
		config:   textCfg,
		toolStep: toolStep,
		history:  smallHistory,
		inputs: []cloudharness.StepInput{{
			DedupID: "evt_tools",
			Message: cloudharness.InputMessage{GroupID: "t-tools", Content: smallHistory[2].(cloudharness.UserMessage)},
		}},
	}); err != nil || !committed {
		t.Fatalf("tools step failed: committed=%t err=%v", committed, err)
	}
	if summaryCalls.Load() != 2 {
		t.Fatalf("large tool schema should push pressure over threshold and trigger compaction, got %d summary calls", summaryCalls.Load())
	}

	if got := estimateImageTokens(0, 0, 8_000); got != defaultImageTokensPerImage {
		t.Fatalf("unknown-dimension image tokens with rate 8000 = %d, want fallback %d", got, defaultImageTokensPerImage)
	}
	if got := estimateImageTokens(1000, 1000, 8_000); got != 8_000 {
		t.Fatalf("known-dimension 1MP image tokens with rate 8000 = %d, want 8000", got)
	}
}

func TestHydrateTokenAnchorReusesClaimWatermark(t *testing.T) {
	stepStateStore := &memoryStepStateStore{}
	anchor := &db.HarnessTokenAnchor{
		EnvelopeDigest:      "digest-1",
		HasUsage:            true,
		InputTokens:         12_345,
		OutputTokens:        678,
		AnchorSurfaceTokens: 1_000,
	}
	claim := db.HarnessTurnClaim{
		Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-wm", SessionUUID: "t-wm"}},
		Watermark: db.HarnessThreadWatermark{
			Exists:      true,
			TailSeq:     4,
			TokenAnchor: anchor,
		},
	}
	w := New(nil, nil, nil)
	step, err := w.newStepExecution(t.Context(), stepParams{
		claim:          claim,
		model:          modelConfig{id: "anthropic/test", contextWindow: 64_000, maxOutputTokens: 4_096},
		stepStateStore: stepStateStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := stepStateStore.readCount(); got != 0 {
		t.Fatalf("stepStateStore reads = %d, want 0 when claim watermark is present", got)
	}
	gotAnchor := step.currentTokenAnchor("t-wm")
	if gotAnchor == nil || gotAnchor.EnvelopeDigest != anchor.EnvelopeDigest || gotAnchor.InputTokens != anchor.InputTokens || gotAnchor.OutputTokens != anchor.OutputTokens {
		t.Fatalf("hydrated anchor = %+v, want %+v", gotAnchor, anchor)
	}
}
