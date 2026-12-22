package agents

import (
	"encoding/json"
	"fmt"
	"testing"

	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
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

	if _, err := normalizeSkills(makeSkills(skillsapi.MaxSessionSkills)); err != nil {
		t.Fatalf("expected %d skills to be accepted, got error: %v", skillsapi.MaxSessionSkills, err)
	}
	want := fmt.Sprintf("skills must contain at most %d skills", skillsapi.MaxSessionSkills)
	if _, err := normalizeSkills(makeSkills(skillsapi.MaxSessionSkills + 1)); err == nil || err.Error() != want {
		t.Fatalf("expected error %q, got %v", want, err)
	}
}
