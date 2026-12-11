package sessioncontract

import (
	"encoding/json"
	"testing"
)

func TestParseHarnessChoiceQuestionnaire(t *testing.T) {
	validPayload := json.RawMessage(`{
		"questions": [
			{"id": "mode", "header": "Mode", "question": "Which mode?", "options": [{"label": "Small", "description": "Fast"}, {"label": "Full"}]},
			{"id": "colors", "question": "Which colors?", "multi_select": true, "options": [{"label": "Blue"}, {"label": "Red"}]},
			{"id": "details", "question": "Any extra details?"}
		]
	}`)
	questionnaire, err := ParseHarnessChoiceQuestionnaire(validPayload)
	if err != nil {
		t.Fatalf("ParseHarnessChoiceQuestionnaire valid = %v", err)
	}
	if len(questionnaire.Questions) != 3 {
		t.Fatalf("questions len = %d, want 3", len(questionnaire.Questions))
	}
	if questionnaire.Questions[0].IsMultiSelect() || !questionnaire.Questions[1].IsMultiSelect() || questionnaire.Questions[2].IsMultiSelect() {
		t.Fatalf("unexpected multi_select flags: %+v", questionnaire.Questions)
	}
	if len(questionnaire.Questions[2].Options) != 0 {
		t.Fatalf("open question options = %+v, want empty", questionnaire.Questions[2].Options)
	}

	invalidPayloads := []struct {
		name    string
		payload string
	}{
		{"empty questions", `{"questions":[]}`},
		{"missing id", `{"questions":[{"question":"Q?"}]}`},
		{"missing question", `{"questions":[{"id":"q1"}]}`},
		{"duplicate question id", `{"questions":[{"id":"q1","question":"A?"},{"id":"q1","question":"B?"}]}`},
		{"blank option label", `{"questions":[{"id":"q1","question":"A?","options":[{"label":"  "}]}]}`},
		{"duplicate option label", `{"questions":[{"id":"q1","question":"A?","options":[{"label":"Yes"},{"label":"Yes"}]}]}`},
	}
	for _, tc := range invalidPayloads {
		if _, err := ParseHarnessChoiceQuestionnaire(json.RawMessage(tc.payload)); err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestHarnessChoiceQuestionnaireAcceptsMultiQuestion(t *testing.T) {
	questionnaire, err := ParseHarnessChoiceQuestionnaire(json.RawMessage(`{
		"questions": [
			{"id": "mode", "question": "Which mode?", "options": [{"label": "Small"}, {"label": "Full"}]},
			{"id": "colors", "question": "Which colors?", "multi_select": true, "options": [{"label": "Blue"}, {"label": "Red"}]},
			{"id": "details", "question": "Any extra details?"}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}

	accepted := []HarnessChoiceResponse{
		{ID: "call_1", Failed: true, Text: "The user declined to answer."},
		{ID: "call_1", Text: `{"answers":[{"id":"mode","selected":["Small"]},{"id":"colors","selected":["Blue","Red"],"custom":"Green"},{"id":"details","selected":[],"custom":"Keep it simple"}]}`},
		{ID: "call_1", Text: `{"answers":[{"id":"mode","selected":[],"custom":"Custom mode"},{"id":"colors","selected":[]},{"id":"details","selected":[]}]}`},
	}
	for i, resp := range accepted {
		if !questionnaire.Accepts(resp) {
			t.Fatalf("accepted[%d] rejected: %+v", i, resp)
		}
	}

	rejected := []struct {
		name string
		text string
	}{
		{"plain text on multi question", `Small`},
		{"empty answers", `{"answers":[]}`},
		{"null answers", `{"answers":null}`},
		{"missing one answer", `{"answers":[{"id":"mode","selected":["Small"]},{"id":"colors","selected":["Blue"]}]}`},
		{"unknown question id", `{"answers":[{"id":"other","selected":["Small"]},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"duplicate answer id", `{"answers":[{"id":"mode","selected":["Small"]},{"id":"mode","selected":["Small"]},{"id":"details","selected":[]}]}`},
		{"missing selected field", `{"answers":[{"id":"mode"},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"unknown option", `{"answers":[{"id":"mode","selected":["Huge"]},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"duplicate selected option", `{"answers":[{"id":"mode","selected":["Small"]},{"id":"colors","selected":["Blue","Blue"]},{"id":"details","selected":[]}]}`},
		{"single select multiple options", `{"answers":[{"id":"mode","selected":["Small","Full"]},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"single select option plus custom", `{"answers":[{"id":"mode","selected":["Small"],"custom":"Other"},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"unknown top-level field", `{"answers":[{"id":"mode","selected":["Small"]},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}],"extra":true}`},
		{"unknown answer field", `{"answers":[{"id":"mode","selected":["Small"],"extra":1},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]}`},
		{"trailing garbage", `{"answers":[{"id":"mode","selected":["Small"]},{"id":"colors","selected":["Blue"]},{"id":"details","selected":[]}]} trailing`},
	}
	for _, tc := range rejected {
		if questionnaire.Accepts(HarnessChoiceResponse{ID: "call_1", Text: tc.text}) {
			t.Fatalf("rejected %s unexpectedly accepted: %s", tc.name, tc.text)
		}
	}
}

func TestHarnessChoiceQuestionnaireAcceptsSingleSelectPlainTextCompat(t *testing.T) {
	questionnaire, err := ParseHarnessChoiceQuestionnaire(json.RawMessage(`{
		"questions": [
			{"id": "color", "question": "Which color?", "options": [{"label": "Blue"}, {"label": "Green"}]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !questionnaire.Accepts(HarnessChoiceResponse{ID: "call_1", Text: "Blue"}) {
		t.Fatal("single-select plain text option was rejected")
	}
	if questionnaire.Accepts(HarnessChoiceResponse{ID: "call_1", Text: "Red"}) {
		t.Fatal("unknown plain text option was accepted")
	}
}
