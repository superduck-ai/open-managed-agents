package fantasy_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmfantasy "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/fantasy"
)

func TestOutboundToolSchema(t *testing.T) {
	const schema = `{
		"type":"object",
		"$defs":{"Payment":{
			"type":"object",
			"properties":{"amount":{"type":"integer"},"payment_id":{"type":"string"}},
			"required":["payment_id","amount"]
		}},
		"properties":{"payment_methods":{"type":"array","items":{"anyOf":[
			{"$ref":"#/$defs/Payment"},{"type":"object","additionalProperties":true}
		]}}},
		"required":["payment_methods"],
		"additionalProperties":false
	}`
	var want any
	if err := json.Unmarshal([]byte(schema), &want); err != nil {
		t.Fatal(err)
	}
	for _, backend := range []string{llm.APIBackendMessages, llm.APIBackendChatCompletions, llm.APIBackendResponses} {
		t.Run(backend, func(t *testing.T) {
			var body struct {
				Tools []struct {
					InputSchema any `json:"input_schema"`
					Parameters  any `json:"parameters"`
					Function    struct {
						Parameters any `json:"parameters"`
					} `json:"function"`
				} `json:"tools"`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode tool request: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"captured"}}`))
			}))

			maxTokens := int64(1024)
			_, err := llmfantasy.NewClient().Complete(t.Context(), llm.CallRequest{
				BaseURL: server.URL, HTTPClient: server.Client(), APIKey: "test-key",
				APIBackend: backend, ModelID: "test-model", MaxOutputTokens: &maxTokens,
				History: []harness.Message{harness.UserMessage{Text: "hi"}},
				Tools:   []harness.ToolSchema{{Name: "book_reservation", Description: "Book a reservation.", InputSchema: json.RawMessage(schema)}},
			})
			server.Close()
			if len(body.Tools) != 1 {
				t.Fatalf("expected one outbound tool, got %d: %v", len(body.Tools), err)
			}
			tool := body.Tools[0]
			got := tool.InputSchema
			switch backend {
			case llm.APIBackendChatCompletions:
				got = tool.Function.Parameters
			case llm.APIBackendResponses:
				got = tool.Parameters
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("outbound tool schema changed: got %#v, want %s", got, schema)
			}
		})
	}
}
