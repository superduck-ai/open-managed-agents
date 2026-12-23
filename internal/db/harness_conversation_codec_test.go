package db

import (
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func toolCallAssistantMessage(calls ...harness.ToolCall) harness.AssistantMessage {
	blocks := make([]harness.AssistantBlock, 0, len(calls))
	for _, call := range calls {
		blocks = append(blocks, harness.ToolCallAssistantBlock(call))
	}
	return harness.NewAssistantMessage(blocks)
}

func TestHarnessConversationCodecRejectsUnknownKind(t *testing.T) {
	if _, err := decodeHarnessMessage(`{"kind":"unknown"}`); err == nil {
		t.Fatal("accepted unknown message kind")
	}
}

func TestHarnessConversationCodecRoundTripsMultipleCallsAndLegacySingleCall(t *testing.T) {
	calls := []harness.ToolCall{
		{ID: "toolu_1", Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		{ID: "toolu_2", Name: "Grep", Arguments: `{"pattern":"foo"}`},
	}
	original := harness.NewAssistantMessage([]harness.AssistantBlock{
		harness.TextAssistantBlock("Checking."),
		harness.ToolCallAssistantBlock(calls[0]),
		harness.ToolCallAssistantBlock(calls[1]),
	})
	encoded, err := encodeHarnessMessage(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeHarnessMessage(encoded)
	if err != nil || !reflect.DeepEqual(decoded, original) {
		t.Fatalf("round-trip = %#v, %v, want %#v", decoded, err, original)
	}
	legacy := `{"kind":"assistant","text":"Checking.","call":{"id":"toolu_1","name":"Read","arguments":"{}"}}`
	gotLegacy, err := decodeHarnessMessage(legacy)
	wantLegacy := harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		TextAssistantBlock("Checking."), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "toolu_1", Name: "Read",
		Arguments: "{}",
	})})

	if err != nil || !reflect.DeepEqual(gotLegacy, wantLegacy) {
		t.Fatalf("legacy decode = %#v, %v, want %#v", gotLegacy, err, wantLegacy)
	}
}

func TestHarnessConversationCodecRoundTripsReasoningBlocks(t *testing.T) {
	encrypted := "enc_payload"
	original := harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ReasoningAssistantBlock(harness.ReasoningBlock{Text: "plan",
			Signature: "sig_1"},
		), harness.ReasoningAssistantBlock(harness.ReasoningBlock{RedactedData: "opaque_blob"}),
		harness.
			ReasoningAssistantBlock(harness.ReasoningBlock{}), harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "summary", ResponsesData: &harness.ReasoningResponsesData{ItemID: "rs_1", EncryptedContent: &encrypted, Summary: []string{"s1"}}}), harness.TextAssistantBlock("Done."), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "toolu_1", Name: "Bash", Arguments: `{"command":"pwd"}`})})

	encoded, err := encodeHarnessMessage(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeHarnessMessage(encoded)
	if err != nil || !reflect.DeepEqual(decoded, original) {
		t.Fatalf("reasoning round-trip = %#v, %v, want %#v", decoded, err, original)
	}
}

func TestHarnessConversationCodecRoundTripsOrderedAssistantBlocks(t *testing.T) {
	original := harness.NewAssistantMessage([]harness.AssistantBlock{
		harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking A", Signature: "sig_a"}),
		harness.TextAssistantBlock("Text A"),
		harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Thinking B", Signature: "sig_b"}),
		harness.TextAssistantBlock("Text B"),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "toolu_1", Name: "Read", Arguments: `{"path":"a"}`}),
	})
	encoded, err := encodeHarnessMessage(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeHarnessMessage(encoded)
	if err != nil || !reflect.DeepEqual(decoded, original) {
		t.Fatalf("ordered blocks round-trip = %#v, %v, want %#v", decoded, err, original)
	}
}

func TestHarnessConversationCodecRoundTripsInterruptedAssistantBlocks(t *testing.T) {
	original := harness.NewInterruptedAssistantMessage([]harness.AssistantBlock{
		harness.ReasoningAssistantBlock(harness.ReasoningBlock{Text: "Partial thinking"}),
		harness.TextAssistantBlock("Partial text A"),
		harness.TextAssistantBlock("Partial text B"),
	})
	encoded, err := encodeHarnessMessage(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeHarnessMessage(encoded)
	if err != nil || !reflect.DeepEqual(decoded, original) {
		t.Fatalf("interrupted blocks round-trip = %#v, %v, want %#v", decoded, err, original)
	}
}

func TestHarnessConversationCodecRoundTripsUserMessageSource(t *testing.T) {
	cases := []harness.UserMessage{
		{Text: "plain input"},
		{
			Text: "<system-reminder>\n<available_skills>\n- `pdf`: Read PDF\n</available_skills>\n</system-reminder>",
			Source: &harness.UserMessageSource{
				Kind:    harness.MessageSourceSkillCatalog,
				Form:    "catalog",
				Update:  true,
				Entries: []harness.SkillCatalogEntry{{Name: "pdf", Description: "Read PDF"}},
			},
		},
		{
			Text:   "<skill_content name=\"pdf\">body</skill_content>",
			Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillInvocation, Name: "pdf", Form: "instructions"},
		},
		{
			Text: "<system-reminder>\n### MCP server: github\n\nUse owner/repo.\n</system-reminder>",
			Source: &harness.UserMessageSource{
				Kind:       harness.MessageSourceMCPInstructions,
				Update:     true,
				MCPServers: []harness.MCPInstructionEntry{{ServerName: "github", Digest: "abc123"}},
			},
		},
		{
			Text: "\n\n<system-reminder>\nRuntime time context\n</system-reminder>\n\n",
			Source: &harness.UserMessageSource{
				Kind:        harness.MessageSourceTimeContext,
				Form:        "snapshot",
				SampledAtMs: 1765260000000,
				Sections:    []harness.ContextSection{{Name: "time-context", Text: "\n\n<system-reminder>\nRuntime time context\n</system-reminder>\n\n"}},
			},
		},
	}
	for _, original := range cases {
		encoded, err := encodeHarnessMessage(original)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeHarnessMessage(encoded)
		if err != nil || !reflect.DeepEqual(decoded, original) {
			t.Fatalf("round-trip = %#v, %v, want %#v", decoded, err, original)
		}
	}
}
