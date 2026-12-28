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
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

type recordingCompactionStarter struct {
	*recordingTurnStarter
	mu        sync.Mutex
	compacted []recordedCompactedEvent
	summaries []db.HarnessStepSummary
}

type recordedCompactedEvent struct {
	compactionID        string
	preCompactionTokens int64
}

func (s *recordingCompactionStarter) PublishHarnessCompactedEvent(_ context.Context, _ db.HarnessTurnClaim, compactionID string, preCompactionTokens int64, summary *db.HarnessStepSummary) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if summary != nil {
		s.summaries = append(s.summaries, *summary)
	}
	s.compacted = append(s.compacted, recordedCompactedEvent{
		compactionID:        compactionID,
		preCompactionTokens: preCompactionTokens,
	})
	return nil
}

func (s *recordingCompactionStarter) compactedEvents() []recordedCompactedEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedCompactedEvent, len(s.compacted))
	copy(out, s.compacted)
	return out
}

func writeTestMessagesSSE(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	encodedText, _ := json.Marshal(text)
	for _, event := range []struct {
		name string
		data string
	}{
		{"message_start", `{"type":"message_start","message":{"id":"msg_ok","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10,"output_tokens":0}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}`, encodedText)},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`},
		{"message_stop", `{"type":"message_stop"}`},
	} {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
	}
}

func TestDefaultWorkerPreStepPrunerAvoidsSummarization(t *testing.T) {
	var upstreamCalls atomic.Int32
	var capturedBody string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Errorf("decode request: %v", err)
		}
		capturedBody = string(raw)
		writeTestMessagesSSE(w, "pruned answer")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, _ := newDirectTestWorker(server.URL)
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-prune"}},
		CodeSession: db.CodeSession{ExternalID: "cs_prune", Model: "test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 8192,
		contextWindow:   128_000,
	}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "read huge log"}, cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_1", Name: "Bash", Arguments: `{"command":"cat huge.log"}`})}),

		cloudharness.ToolResult{CallID: "call_1", Text: strings.Repeat("A", 260_000)}, cloudharness.TextAssistantMessage("seen"), cloudharness.UserMessage{Text: "what failed?"},
	}
	input := cloudharness.StepInput{
		DedupID: "evt_prune",
		Message: cloudharness.InputMessage{GroupID: "t-prune", Content: cloudharness.UserMessage{Text: "what failed?"}},
	}
	msg, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{input},
	})
	if err != nil || !committed || msg.TextContent("\n") != "pruned answer" {
		t.Fatalf("pruned runModelStep = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (prune cleared pressure without summary call)", upstreamCalls.Load())
	}
	if !strings.Contains(capturedBody, "tool result middle pruned") {
		t.Fatalf("expected pruned marker in request body, len=%d", len(capturedBody))
	}
}

func TestDefaultWorkerPreStepPressureCompactionCapsBudgetPersistsAndReinjectsTimeContext(t *testing.T) {
	var summaryCalls atomic.Int32
	var mainCalls atomic.Int32
	var summaryMaxTokens int64
	var mainRequestBody string

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			MaxTokens int64 `json:"max_tokens"`
			Messages  []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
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
			summaryMaxTokens = payload.MaxTokens
			if payload.MaxTokens > 8192 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens exceeds model limit 8192"}}`))
				return
			}
			writeTestMessagesSSE(w, "Checkpoint preserving FACT_42 and prior decisions.")
			return
		}
		mainCalls.Add(1)
		mainRequestBody = bodyText
		writeTestMessagesSSE(w, "continued after pre-step compaction")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	baseWorker, baseStarter := newDirectTestWorker(server.URL)
	compStarter := &recordingCompactionStarter{recordingTurnStarter: baseStarter}
	baseWorker.turnStarter = compStarter
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	baseWorker.WithClock(func() time.Time { return now })

	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-pre-compact", SessionUUID: "sess-pre"}},
		CodeSession: db.CodeSession{ExternalID: "cs_pre", Model: "test"},
		TurnNumber:  3,
		StepNumber:  1,
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "System prompt.",
		maxOutputTokens: 8192,
		contextWindow:   128_000,
	}
	recentTime := now.Add(-2 * time.Minute)
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "FACT_42 " + strings.Repeat("historical detail ", 6000)},
		cloudharness.UserMessage{
			Text: "old time",
			Source: &cloudharness.UserMessageSource{
				Kind:        cloudharness.MessageSourceTimeContext,
				Form:        "snapshot",
				SampledAtMs: recentTime.UnixMilli(),
			},
		}, cloudharness.TextAssistantMessage(strings.Repeat("old analysis ", 6000)), cloudharness.UserMessage{Text: strings.Repeat("more context ", 6000)}, cloudharness.TextAssistantMessage(strings.Repeat("more reply ", 6000)), cloudharness.UserMessage{Text: "final user question"},
	}
	loadedSeqs := []int64{1, 2, 3, 4, 5}
	input := cloudharness.StepInput{
		DedupID: "evt_final",
		Message: cloudharness.InputMessage{GroupID: "t-pre", Content: cloudharness.UserMessage{Text: "final user question"}},
	}

	step, err := baseWorker.newStepExecution(t.Context(), stepParams{
		claim:      claim,
		model:      cfg,
		loadedSeqs: loadedSeqs,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, committed, err := baseWorker.runModelStep(t.Context(), modelStepRequest{
		step:    step,
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{input},
	})
	if err != nil || !committed || msg.TextContent("\n") != "continued after pre-step compaction" {
		t.Fatalf("pre-step compaction result = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if summaryCalls.Load() != 1 || mainCalls.Load() != 1 {
		t.Fatalf("summaryCalls=%d mainCalls=%d, want 1 and 1", summaryCalls.Load(), mainCalls.Load())
	}
	if summaryMaxTokens != 8192 {
		t.Fatalf("summary max_tokens = %d, want capped at model limit 8192", summaryMaxTokens)
	}
	if !strings.Contains(mainRequestBody, "compacted-summary") ||
		!strings.Contains(mainRequestBody, "FACT_42") ||
		!strings.Contains(mainRequestBody, "final user question") {
		t.Fatalf("main request missing compacted checkpoint or retained tail: %s", mainRequestBody)
	}
	if !strings.Contains(mainRequestBody, "Time sampled while preparing turn 3, step 1:") {
		t.Fatalf("expected time-context to re-inject after pre-step compaction removed earlier snapshot: %s", mainRequestBody)
	}
	saved := compStarter.summaries
	if len(saved) != 1 || saved[0].UpToSeq <= 0 || saved[0].UpToSeq > 5 || !strings.Contains(saved[0].Summary, compaction.SummaryOpenTag) {
		t.Fatalf("persisted summaries = %+v, want 1 framed summary within committed seqs", saved)
	}
	compEvents := compStarter.compactedEvents()
	if len(compEvents) != 1 || compEvents[0].preCompactionTokens <= 0 {
		t.Fatalf("published compacted events = %+v, want 1 with pre_compaction_tokens > 0", compEvents)
	}
	if len(baseStarter.sessions) != 1 {
		t.Fatalf("turn sessions opened = %d, want 1 (summary must not open a turn session)", len(baseStarter.sessions))
	}
}

func TestDefaultWorkerRecoversHTTPContextOverflowAcrossProviders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		errorBody string
	}{
		{
			name:      "anthropic prompt too long",
			errorBody: `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
		},
		{
			name:      "dashscope input length range",
			errorBody: `{"type":"error","error":{"type":"invalid_request_error","message":"<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 131072]"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mainAttempts atomic.Int32
			var summaryAttempts atomic.Int32
			var retryBody string
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					MaxTokens int64             `json:"max_tokens"`
					Messages  []json.RawMessage `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				rawMsgs, _ := json.Marshal(payload.Messages)
				bodyText := string(rawMsgs)
				if strings.Contains(bodyText, "CONTEXT CHECKPOINT COMPACTION") {
					summaryAttempts.Add(1)
					writeTestMessagesSSE(w, "overflow handoff summary")
					return
				}
				if mainAttempts.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(tc.errorBody))
					return
				}
				retryBody = bodyText
				writeTestMessagesSSE(w, "recovered from overflow")
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			worker, starter := newDirectTestWorker(server.URL)
			compStarter := &recordingCompactionStarter{recordingTurnStarter: starter}
			worker.turnStarter = compStarter
			claim := db.HarnessTurnClaim{
				Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-ovf"}},
				CodeSession: db.CodeSession{ExternalID: "cs_ovf", Model: "test"},
			}
			cfg := modelConfig{id: "test", prompt: "Work.", maxOutputTokens: 4096, contextWindow: 128_000}
			history := []cloudharness.Message{
				cloudharness.UserMessage{Text: strings.Repeat("old context ", 200)}, cloudharness.TextAssistantMessage(strings.Repeat("old answer ", 200)), cloudharness.UserMessage{Text: "latest question"},
			}
			input := cloudharness.StepInput{
				DedupID: "evt_ovf",
				Message: cloudharness.InputMessage{GroupID: "t-ovf", Content: cloudharness.UserMessage{Text: "latest question"}},
			}
			step, err := worker.newStepExecution(t.Context(), stepParams{
				claim:      claim,
				model:      cfg,
				loadedSeqs: []int64{1, 2},
			})
			if err != nil {
				t.Fatal(err)
			}
			msg, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
				step:    step,
				claim:   claim,
				config:  cfg,
				history: history,
				inputs:  []cloudharness.StepInput{input},
			})
			if err != nil || !committed || msg.TextContent("\n") != "recovered from overflow" {
				t.Fatalf("overflow recovery = (%+v, committed=%t, err=%v)", msg, committed, err)
			}
			if mainAttempts.Load() != 2 || summaryAttempts.Load() != 1 {
				t.Fatalf("mainAttempts=%d summaryAttempts=%d, want 2 and 1", mainAttempts.Load(), summaryAttempts.Load())
			}
			if !strings.Contains(retryBody, "overflow handoff summary") || !strings.Contains(retryBody, "latest question") {
				t.Fatalf("retry payload missing summary or latest question: %s", retryBody)
			}
			if len(starter.sessions) != 1 {
				t.Fatalf("turn sessions = %d, want 1", len(starter.sessions))
			}
			saved := compStarter.summaries
			if len(saved) != 1 || saved[0].UpToSeq != 2 {
				t.Fatalf("saved summaries = %+v, want upToSeq=2", saved)
			}
		})
	}
}

func TestDefaultWorkerImageOffloadEnforcesBudgetRecoversSummaryAndResetsAfterCompaction(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfake-image-payload"))
	var upstreamCalls atomic.Int32
	var receivedImages int
	var receivedBody string

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var payload struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rawMsgs, _ := json.Marshal(payload.Messages)
		receivedBody = string(rawMsgs)
		receivedImages = strings.Count(receivedBody, `"type":"image"`)
		if strings.Contains(receivedBody, "CONTEXT CHECKPOINT COMPACTION") {
			writeTestMessagesSSE(w, "image summary")
			return
		}
		writeTestMessagesSSE(w, "image ok")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	worker, _ := newDirectTestWorker(server.URL)
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{
		Slug:       "anthropic",
		APIBackend: llmproviders.Messages,
		Models: db.LLMModels{{
			ID:            "claude-vision",
			ContextWindow: new(128_000),
			ImageInput: &db.LLMImageInput{
				MaxImages: 1,
			},
		}},
	}})
	selected, err := catalog.Lookup("anthropic/claude-vision")
	if err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-img", SessionUUID: "t-img"}},
		CodeSession: db.CodeSession{ExternalID: "cs_img", Model: "anthropic/claude-vision"},
	}
	cfg := modelConfig{
		id:              "anthropic/claude-vision",
		prompt:          "Inspect images.",
		maxOutputTokens: 4096,
		contextWindow:   128_000,
		selected:        &selected,
	}
	history := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: "first image",
			Blocks: []cloudharness.UserContentBlock{
				{Type: "text", Text: "first image"},
				{Type: "image", MediaType: "image/png", Data: pngB64, FileID: "file_old"},
			},
		}, cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "call_read", Name: "Read", Arguments: `{}`})}),

		cloudharness.ToolResult{
			CallID: "call_read",
			Text:   "read screenshot",
			Media:  []cloudharness.ToolMedia{{MediaType: "image/png", Data: pngB64}},
		},
	}
	input := cloudharness.StepInput{
		DedupID: "evt_img",
		Message: cloudharness.InputMessage{GroupID: "t-img", Content: history[2].(cloudharness.ToolResult)},
	}
	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	msg, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		step:    step,
		claim:   claim,
		config:  cfg,
		history: history,
		inputs:  []cloudharness.StepInput{input},
	})
	if err != nil || !committed || msg.TextContent("\n") != "image ok" {
		t.Fatalf("image offload runModelStep = (%+v, committed=%t, err=%v)", msg, committed, err)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstreamCalls = %d, want 1 (pre-flight offload avoided wasted upstream round trip)", upstreamCalls.Load())
	}
	if receivedImages != 1 || !strings.Contains(receivedBody, imageoffload.DefaultPlaceholder) {
		t.Fatalf("receivedImages=%d body=%s, want 1 retained image and offload placeholder", receivedImages, receivedBody)
	}

	unresolvedHistory := []cloudharness.Message{
		cloudharness.UserMessage{
			Blocks: []cloudharness.UserContentBlock{
				{Type: "image", FileID: "file_missing_from_objects"},
			},
		},
	}
	projected, err := step.pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: "t-img", ModelID: cfg.id}, unresolvedHistory)
	if err != nil {
		t.Fatalf("offloaded file image should skip object store fetch: %v", err)
	}
	if !projected[0].(cloudharness.UserMessage).Blocks[0].Offloaded {
		t.Fatalf("expected replayed offload flag on message 0: %+v", projected[0])
	}

	step.resetImageOffload("t-img")
	afterReset, err := step.pipeline.ProjectHistory(t.Context(), cloudharness.HistoryProjectionInput{ThreadID: "t-img", ModelID: cfg.id}, []cloudharness.Message{
		cloudharness.UserMessage{
			Blocks: []cloudharness.UserContentBlock{
				{Type: "image", MediaType: "image/png", Data: pngB64},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if afterReset[0].(cloudharness.UserMessage).Blocks[0].Offloaded {
		t.Fatalf("image offload decisions should reset when summary epoch advances: %+v", afterReset[0])
	}

	if err := checkImageRequestBudget(cfg, cloudharness.AssembledPrompt{}, []cloudharness.Message{
		cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
			{Type: "image", MediaType: "image/png", Data: pngB64},
			{Type: "image", MediaType: "image/png", Data: pngB64},
		}},
	}); err == nil {
		t.Fatal("expected checkImageRequestBudget error for 2 images when max_images=1")
	}

	smallByteCatalog := llmproviders.NewCatalog([]db.LLMProvider{{
		Slug:       "anthropic",
		APIBackend: llmproviders.Messages,
		Models: db.LLMModels{{
			ID:            "claude-vision",
			ContextWindow: new(128_000),
			ImageInput:    &db.LLMImageInput{MaxImages: 10, MaxRequestImageBytes: 8},
		}},
	}})
	smallByteSelected, err := smallByteCatalog.Lookup("anthropic/claude-vision")
	if err != nil {
		t.Fatal(err)
	}
	byteCfg := cfg
	byteCfg.selected = &smallByteSelected
	byteErr := checkImageRequestBudget(byteCfg, cloudharness.AssembledPrompt{}, []cloudharness.Message{
		cloudharness.UserMessage{Blocks: []cloudharness.UserContentBlock{
			{Type: "image", MediaType: "image/png", Data: pngB64},
		}},
	})
	var offloadErr *imageoffload.RequiredError
	if !isImageOffloadRequired(byteErr, &offloadErr) || offloadErr.OffloadImages != 1 {
		t.Fatalf("byte budget err = %v, want RequiredError(OffloadImages=1)", byteErr)
	}

	headroom := 0
	maxTok := 1024
	if _, err := worker.WithCompactionConfig(compactionbasic.Config{
		PolicyConfig: compactionbasic.PolicyConfig{
			HeadroomTokens: &headroom,
			MaxTokens:      &maxTok,
		},
	}); err != nil {
		t.Fatal(err)
	}
	summaryHistory := []cloudharness.Message{
		cloudharness.UserMessage{
			Text: strings.Repeat("old ", 300),
			Blocks: []cloudharness.UserContentBlock{
				{Type: "text", Text: strings.Repeat("old ", 300)},
				{Type: "image", MediaType: "image/png", Data: pngB64},
				{Type: "image", MediaType: "image/png", Data: pngB64},
			},
		}, cloudharness.TextAssistantMessage(strings.Repeat("ans ", 300)), cloudharness.UserMessage{Text: "tail"},
	}
	summaryStep, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := summaryStep.compaction.basic.CompactRegion(t.Context(), compactionbasic.CompactRequest{
		ThreadID:      "t-img-sum",
		Target:        compactionbasic.ModelTarget{Provider: "anthropic", Model: "claude-vision"},
		ContextWindow: 128_000,
		Prompt:        cloudharness.AssembledPrompt{System: "Work."},
		History:       summaryHistory,
	}, 0, 1)
	if err != nil || res == nil || res.Summary != "image summary" {
		t.Fatalf("summary with excess images should recover via RecoverSummaryError: res=%+v err=%v", res, err)
	}
	if receivedImages != 1 {
		t.Fatalf("recovered summary sent %d images, want 1", receivedImages)
	}
}

func TestWorkerCompactionConfigValidationAndOutputBudgetHelper(t *testing.T) {
	if got := effectiveCompactionMaxOutputTokens(8192, 65536); got != 8192 {
		t.Fatalf("effectiveCompactionMaxOutputTokens(8192, 65536) = %d, want 8192", got)
	}
	if got := effectiveCompactionMaxOutputTokens(8192, 1234); got != 1234 {
		t.Fatalf("effectiveCompactionMaxOutputTokens(8192, 1234) = %d, want 1234", got)
	}
	if got := effectiveCompactionMaxOutputTokens(0, 65536); got != 65536 {
		t.Fatalf("effectiveCompactionMaxOutputTokens(0, 65536) = %d, want 65536", got)
	}
	if got := effectiveCompactionMaxOutputTokens(0, 300_000); got != defaultMaxOutputTokens {
		t.Fatalf("effectiveCompactionMaxOutputTokens(0, 300000) = %d, want %d", got, defaultMaxOutputTokens)
	}
	if got := effectiveCompactionMaxOutputTokens(131072, 65536); got != 65536 {
		t.Fatalf("effectiveCompactionMaxOutputTokens(131072, 65536) = %d, want 65536", got)
	}
	p, err := pruner.New(pruner.Config{})
	if err != nil || p.Config().ThresholdChars != pruner.DefaultThresholdChars {
		t.Fatalf("default pruner = (%+v, %v)", p, err)
	}
}

type inStepCompactionStarter struct {
	*recordingTurnStarter
	mu                sync.Mutex
	sessionsByAttempt []*recordingTurnSession
}

func (s *inStepCompactionStarter) StartInStepCompaction(_ context.Context, claim db.HarnessTurnClaim, qualifiedModelID string) (modelTurnSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := &recordingTurnSession{
		request: &codesessions.ModelRequest{
			StartID:       "sevt_instep_compaction",
			CodeSessionID: claim.CodeSession.ExternalID,
			Model:         qualifiedModelID,
		},
	}
	s.sessionsByAttempt = append(s.sessionsByAttempt, sess)
	return sess, nil
}

func TestSummarizeCompactionRegionOpensAndFinishesInStepModelSpan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestMessagesSSE(w, "## Current State\nCompacted summary.")
	}))
	defer server.Close()

	worker, baseStarter := newDirectTestWorker(server.URL)
	starter := &inStepCompactionStarter{recordingTurnStarter: baseStarter}
	worker.turnStarter = starter

	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "turn-instep", SessionUUID: "sess-instep"}},
		CodeSession: db.CodeSession{ExternalID: "cs-instep", Model: "test"},
	}
	cfg := modelConfig{
		id:              "test",
		prompt:          "Work.",
		maxOutputTokens: 8192,
		contextWindow:   128_000,
	}
	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: cfg})
	if err != nil {
		t.Fatal(err)
	}
	res, err := worker.summarizeCompactionRegion(t.Context(), step, compactionbasic.SummarizationInput{
		SystemPrompt: "Summarize.",
		Messages:     []cloudharness.Message{cloudharness.UserMessage{Text: "hello"}},
		MaxTokens:    512,
		Provider:     "anthropic",
		Model:        cfg.id,
	})
	if err != nil || !strings.Contains(res.Summary, "Compacted summary.") {
		t.Fatalf("summarizeCompactionRegion = (%+v, %v)", res, err)
	}
	if len(starter.sessionsByAttempt) != 1 {
		t.Fatalf("expected 1 StartInStepCompaction call, got %d", len(starter.sessionsByAttempt))
	}
	frames := starter.sessionsByAttempt[0].snapshot()
	if len(frames) != 1 || frames[0].Type != codesessions.HarnessModelFinish || frames[0].Result == nil || frames[0].Result.Next != codesessions.HarnessModelCompacted {
		t.Fatalf("unexpected in-step compaction frames: %+v", frames)
	}
	if frames[0].Result.Facts.Usage.InputTokens == nil || *frames[0].Result.Facts.Usage.InputTokens != 10 {
		t.Fatalf("unexpected in-step compaction usage: %+v", frames[0].Result.Facts.Usage)
	}
}
