package persistence_test

import (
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
	if _, err := codec.DecodeMessage([]byte(`{bad json`)); err == nil {
		t.Fatal("expected malformed JSON to fail")
	}

	if persistence.IsContiguousRange([]persistence.SequencedMessage{{Seq: 1}, {Seq: 3}}, 1, 3) {
		t.Fatal("gapped range must not be contiguous")
	}
	if persistence.IsContiguousRange([]persistence.SequencedMessage{{Seq: 2}}, 1, 1) {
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
		},
		harness.AssistantMessage{
			Text:      "thinking",
			Reasoning: []harness.ReasoningBlock{{Text: "r1", Signature: "sig"}},
			Calls:     []harness.ToolCall{{ID: "c1", Name: "Bash", Arguments: `{"cmd":"ls"}`}},
		},
		harness.NewAssistantMessage([]harness.AssistantBlock{
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking A", Signature: "sig_a"}),
			harness.TextAssistantBlock("Text A"),
			harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking B", Signature: "sig_b"}),
			harness.TextAssistantBlock("Text B"),
			harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash", Arguments: `{"cmd":"ls"}`}),
		}),
		harness.ToolResult{
			CallID: "c1",
			Text:   "output",
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "img", Offloaded: true}},
			Failed: true,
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
	if got := legacyAssistant.(harness.AssistantMessage).Calls; len(got) != 1 || got[0].ID != "c0" {
		t.Fatalf("legacy single call decode = %#v", legacyAssistant)
	}

	if !persistence.IsContiguousRange([]persistence.SequencedMessage{{Seq: 2}, {Seq: 3}}, 2, 3) {
		t.Fatal("expected [2,3] to be contiguous")
	}
	if !persistence.IsContiguousRange(nil, 5, 4) {
		t.Fatal("expected empty range for wantLast < wantFirst to be contiguous")
	}
	if d := persistence.SummaryDigest("hello"); len(d) != 64 {
		t.Fatalf("digest len = %d, want 64", len(d))
	}
}
