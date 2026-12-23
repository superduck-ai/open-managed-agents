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
	return historyBlocks(blocks)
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
	original.Source = harness.ModelSource("test/model")
	encoded, err := encodeHarnessMessage(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeHarnessMessage(encoded)
	if err != nil || !reflect.DeepEqual(decoded, original) {
		t.Fatalf("round-trip = %#v, %v, want %#v", decoded, err, original)
	}
	legacy := `{"kind":"assistant","text":"Checking.","call":{"id":"toolu_1","name":"Read","arguments":"{}"}}`
	if _, err := decodeHarnessMessage(legacy); err == nil {
		t.Fatal("expected legacy assistant format to be rejected")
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

	original.Source = harness.ModelSource("test/model")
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
	original.Source = harness.ModelSource("test/model")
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
	original.Source = harness.ModelSource("test/model")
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
		harness.NewUserMessage("plain input", nil),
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

func TestHarnessRecordUsesOnlyEntryID(t *testing.T) {
	row := harnessSequencedEntryRow{EntryID: "input", EntrySeq: 1, EntryKind: "message", EntryData: `{"id":"input","kind":"user","source":{"kind":"user"}}`}
	if _, err := decodeHarnessEntryRow(row); err == nil {
		t.Fatal("accepted redundant id")
	}
	batch, err := encodeHarnessMessages([]harness.MessageWithID{{ID: "input", Message: harness.NewUserMessage("hi", nil)}})
	if err != nil {
		t.Fatal(err)
	}
	row.EntryKind = batch.kinds[0]
	row.EntryData = batch.data[0]
	got, err := decodeHarnessEntryRow(row)
	if err != nil || got.ID != "input" || got.Seq != 1 {
		t.Fatalf("row = %+v, err = %v", got, err)
	}
}

func historyBlocks(blocks []harness.AssistantBlock) harness.AssistantMessage {
	msg := harness.NewAssistantMessage(blocks)
	msg.Source = harness.ModelSource("test/model")
	return msg
}

func TestSummaryPriceRetainsInteriorChanges(t *testing.T) {
	header := harness.RequestHeader{Reason: harness.RequestHeaderReasonInitial, System: "base"}
	next := harness.RequestHeader{Reason: harness.RequestHeaderReasonChange, System: "updated", Tools: []harness.ToolSchema{{Name: "Read"}}}
	changes := harness.PromptChanges(&header, next, 4)
	input := harness.NewUserMessage("input", nil)
	entries := []harness.SequencedEntry{{Seq: 1, Message: header}, {Seq: 2, Message: harness.PromptChanges(nil, header, 1)[0]}, {Seq: 3, Message: input}, {Seq: 4, Message: next}, {Seq: 5, Message: changes[0]}, {Seq: 6, Message: changes[1]}, {Seq: 7, Message: input}}
	surface := harness.Surface{Messages: []harness.Message{header, input, next, input}, EntrySeqs: []int64{1, 3, 4, 7}}
	price, err := priceSurface(entries, surface, 7, nil)
	if err != nil || !reflect.DeepEqual(price.Seqs, []int64{3, 5, 6, 7}) {
		t.Fatal(price, err)
	}
}
