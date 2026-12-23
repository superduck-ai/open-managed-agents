package cloudharness

import (
	"errors"
	"testing"
)

func TestValidateMessage(t *testing.T) {
	valid := []Message{
		NewUserMessage("hello", nil),
		UserMessage{
			Text:   "with blocks",
			Blocks: []UserContentBlock{{Type: "text", Text: "a"}, {Type: "image", MediaType: "image/png", Data: "abc"}, {Type: "document", MediaType: "application/pdf", FileID: "f1", Title: "doc"}},
			Source: &UserMessageSource{Kind: MessageSourceCompactionCheckpoint, CompactionID: "cmp_1"},
		},
		UserMessage{
			Text:   "snapshot context",
			Source: &UserMessageSource{Kind: MessageSourceRuntimeContext, Form: ContextFormSnapshot},
		},
		NewAssistantMessage([]AssistantBlock{
			ReasoningAssistantBlock(ReasoningBlock{Text: "plan"}),
			TextAssistantBlock("reply"),
			ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Read", Arguments: "{}"}),
		}),
		ToolResult{CallID: "c1", Text: "ok", Media: []ToolMedia{{MediaType: "image/png", SizeBytes: 10, Width: 1, Height: 1}}},
		RequestHeader{Reason: RequestHeaderReasonInitial},
		UnknownMessage{Kind: "future_note", Raw: []byte(`{"kind":"future_note","ignorable":true}`)},
	}
	for i, msg := range valid {
		if err := ValidateMessage(msg); err != nil {
			t.Fatalf("valid[%d] unexpected err: %v", i, err)
		}
	}

	invalid := []struct {
		name string
		msg  Message
	}{
		{"nil message", nil},
		{"user missing source", UserMessage{Text: "hi"}},
		{"user empty source kind", UserMessage{Text: "hi", Source: &UserMessageSource{}}},
		{"user retired plugin source kind", UserMessage{Text: "hi", Source: &UserMessageSource{Kind: "plugin"}}},
		{"user unsupported source form", UserMessage{Text: "hi", Source: &UserMessageSource{Kind: MessageSourceRuntimeContext, Form: "bogus"}}},
		{"user unsupported block type", NewUserMessage("", []UserContentBlock{{Type: "audio"}})},
		{"user text block with media fields", NewUserMessage("", []UserContentBlock{{Type: "text", Text: "a", MediaType: "image/png"}})},
		{"user image block with text", NewUserMessage("", []UserContentBlock{{Type: "image", Text: "bad"}})},
		{"user image negative size", NewUserMessage("", []UserContentBlock{{Type: "image", SizeBytes: -1}})},
		{"user document with image dimensions", NewUserMessage("", []UserContentBlock{{Type: "document", Width: 10}})},
		{"assistant unsupported block type", NewAssistantMessage([]AssistantBlock{{Type: "image"}})},
		{"assistant text with call", NewAssistantMessage([]AssistantBlock{{Type: AssistantBlockTypeText, Text: "a", Call: &ToolCall{ID: "c1", Name: "Read"}}})},
		{"assistant reasoning missing payload", NewAssistantMessage([]AssistantBlock{{Type: AssistantBlockTypeReasoning}})},
		{"assistant reasoning with text", NewAssistantMessage([]AssistantBlock{{Type: AssistantBlockTypeReasoning, Text: "x", Reasoning: &ReasoningBlock{Text: "r"}}})},
		{"assistant tool_call missing payload", NewAssistantMessage([]AssistantBlock{{Type: AssistantBlockTypeToolCall}})},
		{"assistant tool_call missing id", NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(ToolCall{Name: "Read"})})},
		{"assistant tool_call missing name", NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(ToolCall{ID: "c1"})})},
		{"assistant tool_call with text", NewAssistantMessage([]AssistantBlock{{Type: AssistantBlockTypeToolCall, Text: "x", Call: &ToolCall{ID: "c1", Name: "Read"}}})},
		{"tool_result missing call_id", ToolResult{Text: "ok"}},
		{"tool_result negative media size", ToolResult{CallID: "c1", Media: []ToolMedia{{SizeBytes: -1}}}},
		{"request_header invalid reason", RequestHeader{Reason: "bogus"}},
		{"unknown message empty", UnknownMessage{}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMessage(tc.msg); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("err = %v, want ErrInvalidMessage", err)
			}
		})
	}
}

func TestValidateToolCallRelationships(t *testing.T) {
	validCases := []struct {
		name string
		msgs []Message
	}{
		{
			name: "paired calls and results",
			msgs: []Message{
				UserMessage{Text: "go"},
				NewAssistantMessage([]AssistantBlock{
					ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Read", Arguments: "{}"}),
					ToolCallAssistantBlock(ToolCall{ID: "c2", Name: "Grep", Arguments: "{}"}),
				}),
				ToolResult{CallID: "c2", Text: "r2"},
				ToolResult{CallID: "c1", Text: "r1"},
				TextAssistantMessage("done"),
			},
		},
		{
			name: "open call at tail allowed",
			msgs: []Message{
				NewAssistantMessage([]AssistantBlock{
					ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Bash", Arguments: "{}"}),
				}),
			},
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateToolCallRelationships(tc.msgs); err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name string
		msgs []Message
	}{
		{
			name: "unmatched tool result",
			msgs: []Message{
				ToolResult{CallID: "orphan", Text: "ok"},
			},
		},
		{
			name: "duplicate tool result for same call",
			msgs: []Message{
				NewAssistantMessage([]AssistantBlock{
					ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Read", Arguments: "{}"}),
				}),
				ToolResult{CallID: "c1", Text: "first"},
				ToolResult{CallID: "c1", Text: "second"},
			},
		},
		{
			name: "duplicate open tool call id",
			msgs: []Message{
				NewAssistantMessage([]AssistantBlock{
					ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Read", Arguments: "{}"}),
					ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Grep", Arguments: "{}"}),
				}),
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateToolCallRelationships(tc.msgs); !errors.Is(err, ErrInvalidToolCallRelationship) {
				t.Fatalf("err = %v, want ErrInvalidToolCallRelationship", err)
			}
		})
	}

	entries := []SequencedEntry{
		{Seq: 1, Kind: EntryKindMessage, Message: NewAssistantMessage([]AssistantBlock{ToolCallAssistantBlock(ToolCall{ID: "c1", Name: "Read"})})},
		{Seq: 2, Kind: EntryKindMessage, Message: ToolResult{CallID: "c1", Text: "ok"}},
	}
	if err := ValidateSequencedEntryRelationships(entries); err != nil {
		t.Fatalf("ValidateSequencedEntryRelationships valid failed: %v", err)
	}
	badEntries := []SequencedEntry{
		{Seq: 1, Kind: EntryKindMessage, Message: ToolResult{CallID: "missing", Text: "ok"}},
	}
	if err := ValidateSequencedEntryRelationships(badEntries); !errors.Is(err, ErrInvalidToolCallRelationship) {
		t.Fatalf("ValidateSequencedEntryRelationships invalid err = %v", err)
	}
}
