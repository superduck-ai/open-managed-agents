package messages

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestDirectExecutorObservesMessagesAndChatCompletionsWithoutHTTPGateway(t *testing.T) {
	var sawAPIKey, sawModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		sawModel = body.Model
		switch r.URL.Path {
		case "/v1/messages":
			sawAPIKey = r.Header.Get("X-Api-Key")
			w.Header().Set("Request-Id", "req_msg_1")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":11,\"output_tokens\":0}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case "/v1/chat/completions":
			sawAPIKey = r.Header.Get("Authorization")
			w.Header().Set("X-Request-Id", "req_chat_1")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"chat_1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	executor := NewDirectExecutor(nil, nil, nil).WithUpstreamResolver(func(_ context.Context, _ DirectScope, modelID string) (llmproviders.Upstream, error) {
		backend := llmproviders.Messages
		if strings.HasPrefix(modelID, "openai/") {
			backend = llmproviders.ChatCompletions
		}
		return llmproviders.Upstream{
			APIBackend:       backend,
			BaseURL:          upstream.URL,
			APIKey:           "sk-real-upstream",
			ModelID:          "upstream-real-model",
			QualifiedModelID: modelID,
		}, nil
	})

	startedModel := ""
	client, call := executor.NewClient(DirectScope{
		CodeSessionExternalID: "cse_direct",
		OnStart: func(_ context.Context, qualified string, _ *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
			startedModel = qualified
			return &codesessions.ModelRequest{CodeSessionID: "cse_direct", StartID: "sevt_1"}, nil
		},
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://oma.direct.internal/v1/messages", strings.NewReader(`{"model":"default/claude","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer worker-internal-should-strip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	facts, ok := call.Facts()
	if !ok || !call.Started() || facts.ErrorType != "" || facts.EndedAt.IsZero() || facts.StartedAt.IsZero() || facts.FirstTokenAt.IsZero() || facts.FirstTokenAt.Before(facts.StartedAt) || facts.EndedAt.Before(facts.FirstTokenAt) {
		t.Fatalf("messages facts=%+v ok=%v started=%v", facts, ok, call.Started())
	}
	if startedModel != "default/claude" || sawModel != "upstream-real-model" || sawAPIKey != "sk-real-upstream" || facts.UpstreamRequestID != "req_msg_1" {
		t.Fatalf("started=%q sawModel=%q sawKey=%q reqID=%q", startedModel, sawModel, sawAPIKey, facts.UpstreamRequestID)
	}
	if facts.Usage.InputTokens == nil || *facts.Usage.InputTokens != 11 || facts.Usage.OutputTokens == nil || *facts.Usage.OutputTokens != 4 {
		t.Fatalf("unexpected messages usage: %+v", facts.Usage)
	}

	chatClient, chatCall := executor.NewClient(DirectScope{CodeSessionExternalID: "cse_direct"})
	chatReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://oma.direct.internal/v1/chat/completions", strings.NewReader(`{"model":"openai/deepseek","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	chatResp, err := chatClient.Do(chatReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(chatResp.Body)
	_ = chatResp.Body.Close()

	chatFacts, ok := chatCall.Facts()
	if !ok || chatFacts.ErrorType != "" || chatFacts.StartedAt.IsZero() || chatFacts.FirstTokenAt.IsZero() || chatFacts.UpstreamRequestID != "req_chat_1" || sawAPIKey != "Bearer sk-real-upstream" {
		t.Fatalf("chat facts=%+v ok=%v sawKey=%q", chatFacts, ok, sawAPIKey)
	}
	if chatFacts.Usage.InputTokens == nil || *chatFacts.Usage.InputTokens != 9 || chatFacts.Usage.OutputTokens == nil || *chatFacts.Usage.OutputTokens != 2 {
		t.Fatalf("unexpected chat usage: %+v", chatFacts.Usage)
	}

	budgetClient, budgetCall := executor.NewClient(DirectScope{
		OnStart: func(context.Context, string, *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
			return nil, db.ErrSessionBudgetReached
		},
	})
	budgetReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://oma.direct.internal/v1/messages", strings.NewReader(`{"model":"default/claude","messages":[]}`))
	if _, err := budgetClient.Do(budgetReq); err == nil {
		t.Fatal("expected budget start rejection")
	}
	if budgetCall.Started() {
		t.Fatal("call must not mark started when OnStart fails")
	}
}
