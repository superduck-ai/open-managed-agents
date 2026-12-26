package harnessmemory

import (
	"encoding/json"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name, raw, stage string
		text             bool
	}{
		{"bash", `{"file_path":"/mnt/memory/user/a"}`, "", false},
		{"read", `{"file_path":"/mnt/memory/user/../../a"}`, "", false},
		{"write", `{"file_path":"/mnt/memory-other/a"}`, "", false},
		{"read", `{"file_path":`, "", false},
		{"Grep", `{"path":"/mnt/memory/user","output_mode":"files_with_matches"}`, "search", false},
		{"grep", `{"path":"/mnt/memory","output_mode":"content"}`, "search", true},
		{"glob", `{"pattern":"/mnt/memory/user/**/*.md"}`, "search", false},
		{"Read", `{"file_path":"/mnt/memory/user/n.md"}`, "read", true},
	} {
		op, ok := Parse(tc.name, json.RawMessage(tc.raw))
		if ok != (tc.stage != "") || op.Stage != tc.stage || op.ReturnsText != tc.text {
			t.Errorf("unexpected classification for %s", tc.name)
		}
	}
}
