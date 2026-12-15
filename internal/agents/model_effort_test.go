package agents

import (
	"encoding/json"
	"testing"
)

func TestNormalizeModelRejectsInvalidEffort(t *testing.T) {
	for _, value := range []string{`"none"`, `""`, `"LOW"`, `"invalid"`, `4`, `true`, `[]`, `{}`, `{"type":false}`, `{"type":"unsupported"}`} {
		if _, err := normalizeModel(json.RawMessage(`{"id":"deepseek-flash","effort":` + value + `}`)); err == nil {
			t.Fatalf("invalid effort accepted: %s", value)
		}
	}
}

func TestNormalizeModelPreservesNativeEffortJSON(t *testing.T) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		for _, value := range []string{`"` + level + `"`, `{"type":"` + level + `"}`} {
			raw := json.RawMessage(`{"id":"deepseek-flash","effort":` + value + `,"inference_geo":"us"}`)
			model, err := normalizeModel(raw)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(model)
			if err != nil {
				t.Fatal(err)
			}
			var stored struct {
				ID     string `json:"id"`
				Speed  string `json:"speed"`
				Effort struct {
					Type string `json:"type"`
				} `json:"effort"`
				Geo string `json:"inference_geo"`
			}
			if err = json.Unmarshal(encoded, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Effort.Type != level || stored.ID != "deepseek-flash" || stored.Speed != "standard" || stored.Geo != "us" {
				t.Fatalf("model field lost: %s", encoded)
			}
			override, err := NormalizeSessionModelOverride(raw, identityModelID)
			if err != nil || string(override) != string(encoded) {
				t.Fatalf("override normalization differs: %s %v", override, err)
			}
		}
	}
}

func TestNormalizeModelOmittedOrNullEffortUsesDefault(t *testing.T) {
	for _, raw := range []string{`{"id":"deepseek-flash"}`, `{"id":"deepseek-flash","effort":null}`} {
		model, err := normalizeModel(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(model)
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["effort"]; ok {
			t.Fatalf("default effort must stay omitted: %s", encoded)
		}
	}
}

func TestRetainEffortOnSameModelUpdate(t *testing.T) {
	current := json.RawMessage(`{"id":"default/deepseek/deepseek-flash","speed":"standard","effort":{"type":"high"}}`)

	for _, request := range []string{
		`{"id":"default/deepseek/deepseek-flash","speed":"fast"}`,
		`"default/deepseek/deepseek-flash"`,
	} {
		next, err := normalizeModel(json.RawMessage(request))
		if err != nil {
			t.Fatalf("%s failed: %v", request, err)
		}
		got := retainEffortOnSameModelUpdate(current, json.RawMessage(request), next)
		if got.Effort == nil || got.Effort.Type != "high" {
			t.Fatalf("request %s effort = %+v, want high", request, got.Effort)
		}
	}

	clearedReq := json.RawMessage(`{"id":"default/deepseek/deepseek-flash","effort":null}`)
	clearedNext, err := normalizeModel(clearedReq)
	if err != nil {
		t.Fatal(err)
	}
	if got := retainEffortOnSameModelUpdate(current, clearedReq, clearedNext); got.Effort != nil {
		t.Fatalf("explicit null effort was retained: %+v", got.Effort)
	}

	changedReq := json.RawMessage(`{"id":"openai/deepseek/deepseek-flash"}`)
	changedNext, err := normalizeModel(changedReq)
	if err != nil {
		t.Fatal(err)
	}
	if got := retainEffortOnSameModelUpdate(current, changedReq, changedNext); got.Effort != nil {
		t.Fatalf("different model id retained old effort: %+v", got.Effort)
	}
}
