package agents

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestNormalizeSkillsLimit(t *testing.T) {
	makeSkills := func(count int) json.RawMessage {
		items := make([]map[string]string, count)
		for i := range count {
			items[i] = map[string]string{
				"type":     "custom",
				"skill_id": fmt.Sprintf("skill_%03d", i),
				"version":  "v1",
			}
		}
		raw, err := json.Marshal(items)
		if err != nil {
			t.Fatalf("marshal skills: %v", err)
		}
		return raw
	}

	if _, err := normalizeSkills(makeSkills(500)); err != nil {
		t.Fatalf("expected 500 skills to be accepted, got error: %v", err)
	}
	want := "skills must contain at most 500 skills"
	if _, err := normalizeSkills(makeSkills(501)); err == nil || err.Error() != want {
		t.Fatalf("expected error %q, got %v", want, err)
	}
}
