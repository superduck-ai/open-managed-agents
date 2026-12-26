package harnesstranscript

import (
	"fmt"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func viewFixture() []db.HarnessTranscriptEntry {
	return []db.HarnessTranscriptEntry{
		{Seq: 1, Kind: "user/message", Data: `{"source":{"kind":"user"},"content":[{"type":"text","text":"node-000192 ref=abc"},{"type":"image","text":"private"}]}`},
		{Seq: 2, Kind: "assistant/message", Data: `{"message":{"content":[{"type":"reasoning","text":"private"},{"type":"text","text":"ok"},{"type":"tool_call","name":"Read","id":"a"}]}}`},
		{Seq: 3, Kind: "tool/result", Data: `{"message":{"toolCallId":"a","content":[{"type":"text","text":"read output"}]}}`},
		{Seq: 4, Kind: "system/message", Data: `{"text":"private"}`},
		{Seq: 5, Kind: "user/message", Data: `{"source":{"kind":"time-context"},"content":[{"type":"text","text":"private"}]}`},
		{Seq: 6, Kind: "compaction/summary", Data: `{"shadowedSeqs":[1,2,3,4,5],"summary":[{"type":"text","text":"Nodes | list"}]}`},
		{Seq: 7, Kind: "user/message", Data: `{"source":{"kind":"compact-checkpoint"},"sourceEventSeqs":[6,1,2,3,4,5]}`},
	}
}

func TestViewVisibility(t *testing.T) {
	if SupportsView([]byte(`{"multiagent":{"agents":[]}}`)) || SupportsView([]byte("{")) {
		t.Fatal("unsafe scope")
	}
	entries := viewFixture()
	if _, err := renderView(entries[1:]); err == nil {
		t.Fatal("gap accepted")
	}
	if files, err := renderView(entries[:6]); err != nil || len(files) > 0 {
		t.Fatal("uncommitted summary visible")
	}
	turn := "d"
	entries[0].TurnUUID = &turn
	entries = append(entries, db.HarnessTranscriptEntry{Seq: 8, Kind: "turn_discarded", Data: `{"turn_uuid":"d"}`})
	files, err := renderView(entries)
	if err != nil || len(files) != 2 || strings.Contains(files[0].Text, "node-") {
		t.Fatal("discarded turn visible")
	}
}

func TestViewRepeatedCompaction(t *testing.T) {
	entries := append(viewFixture(), db.HarnessTranscriptEntry{Seq: 8, Kind: "compaction/summary", Data: `{"shadowedSeqs":[7],"summary":[{"type":"text","text":"new"}]}`}, db.HarnessTranscriptEntry{Seq: 9, Kind: "user/message", Data: `{"source":{"kind":"compact-checkpoint"},"sourceEventSeqs":[8,7]}`})
	files, err := renderView(entries)
	if err != nil || len(files) != 2 {
		t.Fatal(err, len(files))
	}
	if files[0].Name != "segment_001.md" || files[1].Name != "INDEX.md" || !strings.Contains(files[1].Text, "segment_001.md | 3 |") {
		t.Fatal(files[1])
	}
	if strings.Contains(files[0].Text, "private") || !strings.Contains(files[0].Text, "node-000192 ref=abc") || !strings.Contains(files[0].Text, "read output") {
		t.Fatal(files[0])
	}
}

func TestViewWholeTurnLimit(t *testing.T) {
	var index strings.Builder
	d := renderSegment(1000, viewEvent{Shadowed: []int64{1, 2}}, map[int64]viewTurn{1: {"User", "first"}, 2: {"User", strings.Repeat("x", maxSegmentBytes)}}, viewFixture()[0].CreatedAt, &index)
	if d.Name != "segment_1000.md" || !strings.Contains(d.Text, "first") || !strings.Contains(d.Text, fmt.Sprintf("TRUNCATED at %d", maxSegmentBytes)) || len(d.Text) > maxSegmentBytes {
		t.Fatal("invalid truncation")
	}
}

func TestSummaryKeywords(t *testing.T) {
	for text, want := range map[string]string{
		"8. Current Work: section summary technical concepts.":                                                "",
		"## 1. Intro\nGenericWord\n## 8. Current Work\nCompactionMode CompactionMode\n## 9. Next\nOtherThing": "CompactionMode",
		"8. Current Work: AuthMiddleware RedisCache\n9. Next Step":                                            "AuthMiddleware, RedisCache",
		"PostgresAdapter JwtRefresh":                                                                          "PostgresAdapter, JwtRefresh",
		"Alpha Beta Charlie Delta Echo Foxtrot Golf Hotel India":                                              "Alpha, Beta, Charlie, Delta, Echo, Foxtrot, Golf, Hotel",
	} {
		if got := summaryKeywords(text); got != want {
			t.Errorf("keywords %q want %q", got, want)
		}
	}
}
