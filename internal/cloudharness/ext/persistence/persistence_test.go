package persistence_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
)

func TestPersistenceCodecAndContiguityRejectInvalidInputs(t *testing.T) {
	codec := persistence.JSONMessageCodec{}
	if _, err := codec.DecodeMessage([]byte(`{"kind":"unknown"}`)); err == nil {
		t.Fatal("expected unknown kind to fail")
	}
	if _, err := codec.DecodeMessage([]byte(`{"kind":"","ignorable":true}`)); err == nil {
		t.Fatal("expected empty ignorable kind to fail")
	}
	if _, err := codec.DecodeMessage([]byte(`{bad json`)); err == nil {
		t.Fatal("expected malformed JSON to fail")
	}

	if persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 1}, {Seq: 3}}, 1, 3) {
		t.Fatal("gapped range must not be contiguous")
	}
	if persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 2}}, 1, 1) {
		t.Fatal("wrong starting seq must not be contiguous")
	}

	fmtErr := &persistence.FormatUnsupportedError{ThreadID: "t1", Version: 9, SupportedVersion: 2, Path: "/tmp/t1.jsonl"}
	if !errors.Is(fmtErr, persistence.ErrFormatUnsupported) || !strings.Contains(fmtErr.Error(), "newer than supported") {
		t.Fatalf("FormatUnsupportedError = %v", fmtErr)
	}
	cause := errors.New("bad crc")
	corruptErr := &persistence.CorruptionError{ThreadID: "t1", Path: "/tmp/t1.jsonl", Reason: "checksum mismatch", Cause: cause}
	if !errors.Is(corruptErr, persistence.ErrCorruption) || !errors.Is(corruptErr, cause) {
		t.Fatalf("CorruptionError unwrap failed: %v", corruptErr)
	}
}

func TestPersistenceCodecRoundTripsAllMessageTypes(t *testing.T) {
	codec := persistence.JSONMessageCodec{}
	msgs := []harness.Message{
		harness.UserMessage{
			Text:   "hello",
			Blocks: []harness.UserContentBlock{{Type: "image", MediaType: "image/png", Data: "abc", Offloaded: true}},
			Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint, CompactionID: "cmp_1"},
		}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r1",
				Signature: "sig"}), harness.
			TextAssistantBlock("thinking"), harness.
			ToolCallAssistantBlock(harness.ToolCall{ID: "c1",
				Name: "Bash", Arguments: `{"cmd":"ls"}`})}),

		harness.NewAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking A", Signature: "sig_a"}),
			harness.TextAssistantBlock("Text A"),
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking B", Signature: "sig_b"}),
			harness.TextAssistantBlock("Text B"),
			harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash", Arguments: `{"cmd":"ls"}`}),
		}),
		harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Partial thought"}),
			harness.TextAssistantBlock("Partial reply"),
		}), harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r2"}), harness.
			TextAssistantBlock("legacy interrupted")}),

		harness.ToolResult{
			CallID: "c1",
			Text:   "output",
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "img", Offloaded: true}},
			Failed: true,
		},
		harness.RequestHeader{
			Reason: harness.RequestHeaderReasonInitial,
			Digest: harness.ComputeRequestHeaderDigest(
				harness.RequestModelConfig{
					Provider:        "anthropic",
					Model:           "anthropic/claude-sonnet-4-6",
					APIBackend:      "messages",
					Effort:          "high",
					MaxOutputTokens: 16384,
					ContextWindow:   200000,
				},
				"system prompt",
				[]harness.ToolSchema{{Name: "Bash", Description: "Run shell", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			),
			Config: harness.RequestModelConfig{
				Provider:        "anthropic",
				Model:           "anthropic/claude-sonnet-4-6",
				APIBackend:      "messages",
				Effort:          "high",
				MaxOutputTokens: 16384,
				ContextWindow:   200000,
			},
			System: "system prompt",
			Tools:  []harness.ToolSchema{{Name: "Bash", Description: "Run shell", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		},
	}
	for i, original := range msgs {
		encoded, err := codec.EncodeMessage(original)
		if err != nil {
			t.Fatalf("case %d encode: %v", i, err)
		}
		decoded, err := codec.DecodeMessage([]byte(encoded))
		if err != nil {
			t.Fatalf("case %d decode: %v", i, err)
		}
		if !reflect.DeepEqual(decoded, original) {
			t.Fatalf("case %d round-trip mismatch:\ngot:  %#v\nwant: %#v", i, decoded, original)
		}
	}

	legacyAssistant, err := codec.DecodeMessage([]byte(`{"kind":"assistant","call":{"id":"c0","name":"Read","arguments":"{}"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := legacyAssistant.(harness.AssistantMessage).ToolCalls(); len(got) != 1 || got[0].ID != "c0" {
		t.Fatalf("legacy single call decode = %#v", legacyAssistant)
	}
	legacyScattered, err := codec.DecodeMessage([]byte(`{"kind":"assistant","text":"hi","reasoning":[{"text":"r1","signature":"sig"}],"calls":[{"id":"c1","name":"Bash","arguments":"{}"}],"interrupted":true}`))
	if err != nil {
		t.Fatal(err)
	}
	wantScattered := harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{
		harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "r1", Signature: "sig"}),
		harness.TextAssistantBlock("hi"),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash", Arguments: "{}"}),
	})
	if !reflect.DeepEqual(legacyScattered, wantScattered) {
		t.Fatalf("legacy scattered decode = %#v, want %#v", legacyScattered, wantScattered)
	}
	reencodedAssistant, err := codec.EncodeMessage(wantScattered)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reencodedAssistant, `"assistant_blocks":[`) || strings.Contains(reencodedAssistant, `"calls":[`) {
		t.Fatalf("assistant encode must use assistant_blocks only: %s", reencodedAssistant)
	}

	if !persistence.IsContiguousRange([]persistence.SequencedEntry{{Seq: 2}, {Seq: 3}}, 2, 3) {
		t.Fatal("expected [2,3] to be contiguous")
	}
	if !persistence.IsContiguousRange(nil, 5, 4) {
		t.Fatal("expected empty range for wantLast < wantFirst to be contiguous")
	}

	rawHeader, err := codec.EncodeMessage(harness.RequestHeader{
		Reason: harness.RequestHeaderReasonInitial,
		Digest: "d1",
		Config: harness.RequestModelConfig{Model: "m1"},
	})
	if err != nil {
		t.Fatalf("encode request header: %v", err)
	}
	if !strings.Contains(rawHeader, `"ignorable":true`) {
		t.Fatalf("expected request_header JSON to carry ignorable=true: %s", rawHeader)
	}

	futureRaw := `{"kind":"future_annotation","ignorable":true,"payload":{"note":"hi"}}`
	decodedFuture, err := codec.DecodeMessage([]byte(futureRaw))
	if err != nil {
		t.Fatalf("decode ignorable unknown kind: %v", err)
	}
	unknown, ok := decodedFuture.(harness.UnknownMessage)
	if !ok || unknown.Kind != "future_annotation" || string(unknown.Raw) != futureRaw {
		t.Fatalf("unexpected decoded unknown message: %#v", decodedFuture)
	}
	reencodedFuture, err := codec.EncodeMessage(unknown)
	if err != nil {
		t.Fatalf("re-encode unknown message: %v", err)
	}
	if reencodedFuture != futureRaw {
		t.Fatalf("re-encoded unknown message = %s, want %s", reencodedFuture, futureRaw)
	}
}
