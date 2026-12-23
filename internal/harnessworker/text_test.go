package harnessworker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestHarnessModelSendsTimeReminderAfterToolResult(t *testing.T) {
	type textBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type modelRequest struct {
		Model      string      `json:"model"`
		MaxTokens  int64       `json:"max_tokens"`
		System     []textBlock `json:"system"`
		ToolChoice *struct {
			DisableParallelToolUse *bool `json:"disable_parallel_tool_use"`
		} `json:"tool_choice"`
		Messages []struct {
			Role    string      `json:"role"`
			Content []textBlock `json:"content"`
		} `json:"messages"`
	}
	requests := make(chan modelRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request modelRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests <- request
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"request captured"}}`))
	}))
	defer server.Close()
	worker := Worker{}
	claim := db.HarnessTurnClaim{CodeSession: db.CodeSession{Model: "selected/test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Work carefully."}}`)}}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{
		{Slug: "other", Models: db.LLMModels{{ID: "test", MaxOutputTokens: new(2048)}}},
		{Slug: "selected", Models: db.LLMModels{{ID: "test", MaxOutputTokens: new(8192)}}},
	})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	model, _, err := worker.model(t.Context(), config, nil, redirectTestClient(server))
	if err != nil {
		t.Fatal(err)
	}
	step, err := worker.newStepExecution(t.Context(), stepParams{claim: claim, model: config})
	if err != nil {
		t.Fatal(err)
	}
	history := []cloudharness.Message{
		cloudharness.UserMessage{Text: "Run the tests."}, cloudharness.NewAssistantMessage([]cloudharness.
			AssistantBlock{cloudharness.ToolCallAssistantBlock(cloudharness.ToolCall{ID: "toolu_test_1",
			Name: "Bash", Arguments: `{"command":"go test ./a"}`,
		}), cloudharness.
			ToolCallAssistantBlock(
				cloudharness.ToolCall{ID: "toolu_test_2", Name: "Bash", Arguments: `{"command":"go test ./b"}`})}),

		cloudharness.ToolResult{CallID: "toolu_test_1", Text: "passed a"},
		cloudharness.ToolResult{CallID: "toolu_test_2", Text: "passed b"},
	}
	preStep, err := step.pipeline.PrepareStep(t.Context(), cloudharness.PrepareStepInput{
		ThreadID: "thread-1",
		Inputs: []cloudharness.StepInput{{
			DedupID: "toolu_test_1:result",
			Message: cloudharness.InputMessage{GroupID: "thread-1", Content: cloudharness.ToolResult{CallID: "toolu_test_1", Text: "passed a"}},
		}},
		History: history,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, injected := range preStep.InjectedMessages {
		history = append(history, injected.Message)
	}
	if _, err := model.Complete(t.Context(), history); err == nil {
		t.Fatal("expected the mock gateway to reject the captured request")
	}
	var request modelRequest
	select {
	case request = <-requests:
	default:
		t.Fatal("the model request did not reach the gateway")
	}
	if request.Model != "selected/test" || request.MaxTokens != 8192 {
		t.Fatalf("request model = %q, max_tokens = %d, want selected/test and 8192", request.Model, request.MaxTokens)
	}
	if request.ToolChoice != nil && request.ToolChoice.DisableParallelToolUse != nil && *request.ToolChoice.DisableParallelToolUse {
		t.Fatalf("parallel tool use was disabled: %+v", request.ToolChoice)
	}
	if len(request.System) != 1 || !strings.Contains(request.System[0].Text, "# Agent instructions\n\nWork carefully.") ||
		strings.Contains(request.System[0].Text, "<system-reminder>") ||
		strings.Contains(request.System[0].Text, "Runtime time context") {
		t.Fatalf("unexpected system prompt: %+v", request.System)
	}
	if len(request.Messages) != 3 || len(request.Messages[0].Content) != 1 || request.Messages[0].Content[0].Text != "Run the tests." {
		t.Fatalf("user message changed: %+v", request.Messages)
	}
	if len(request.Messages[1].Content) != 2 || request.Messages[1].Content[0].Type != "tool_use" || request.Messages[1].Content[1].Type != "tool_use" {
		t.Fatalf("assistant message did not include both tool calls: %+v", request.Messages[1])
	}
	next := request.Messages[2]
	if next.Role != "user" || len(next.Content) != 3 || next.Content[0].Type != "tool_result" || next.Content[1].Type != "tool_result" ||
		next.Content[2].Type != "text" || !strings.HasPrefix(next.Content[2].Text, "\n\n<system-reminder>\n") ||
		!strings.Contains(next.Content[2].Text, "separate from the user's message") ||
		!strings.Contains(next.Content[2].Text, "+08:00[Asia/Shanghai]") ||
		!strings.Contains(next.Content[2].Text, "Time zone: Asia/Shanghai. Interpret otherwise-unqualified dates and times in this zone.") ||
		strings.Contains(strings.ToLower(next.Content[2].Text), "browser") {
		t.Fatalf("unexpected tool results or reminder: %+v", next)
	}
}
