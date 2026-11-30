package db

import (
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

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
	original := harness.AssistantMessage{Text: "Checking.", Calls: calls}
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
	wantLegacy := harness.AssistantMessage{Text: "Checking.", Calls: []harness.ToolCall{{ID: "toolu_1", Name: "Read", Arguments: "{}"}}}
	if err != nil || !reflect.DeepEqual(gotLegacy, wantLegacy) {
		t.Fatalf("legacy decode = %#v, %v, want %#v", gotLegacy, err, wantLegacy)
	}
}

func TestHarnessConversationCodecRoundTripsUserMessageSource(t *testing.T) {
	cases := []harness.UserMessage{
		{Text: "plain input"},
		{
			Text: "<system-reminder>\n<available_skills>\n- `pdf`: Read PDF\n</available_skills>\n</system-reminder>",
			Source: &harness.UserMessageSource{
				Kind:    harness.MessageSourceSkillCatalog,
				Update:  true,
				Entries: []harness.SkillCatalogEntry{{Name: "pdf", Description: "Read PDF"}},
			},
		},
		{
			Text:   "<skill_content name=\"pdf\">body</skill_content>",
			Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillInvocation, Name: "pdf"},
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
