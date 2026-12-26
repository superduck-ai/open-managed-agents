package codesessions

import (
	"context"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/harnesstranscript"
)

func TestTranscriptRoute(t *testing.T) {
	for _, arg := range []string{`{"path":"/mnt/transcripts/compaction/../x","pattern":"x"}`, `{"pattern":"x","path":"/mnt/transcripts/compaction2"}`, `{"pattern":"x","path":"/mnt/transcripts/compaction","-A":1}`} {
		if _, ok := parseTranscriptQuery("grep", []byte(arg)); ok {
			t.Fatal(arg)
		}
	}
	for _, tc := range []struct{ name, args, want string }{
		{"read", `{"file_path":"/mnt/transcripts/compaction/segment_001.md","start_line":1,"end_line":2}`, "2\tNode-000192 abc\n"},
		{"grep", `{"path":"/mnt/transcripts/compaction","pattern":"node-000192","-i":true,"output_mode":"content"}`, "segment_001.md:2:Node-000192 abc"},
		{"grep", `{"path":"/mnt/transcripts/compaction","pattern":"Node","output_mode":"count"}`, "segment_001.md:1"},
		{"glob", `{"pattern":"/mnt/transcripts/compaction/segment_*.md"}`, "segment_001.md"},
	} {
		q, ok := parseTranscriptQuery(tc.name, []byte(tc.args))
		if !ok {
			t.Fatal(tc)
		}
		r, ok := q.run(t.Context(), tc.name, []harnesstranscript.Document{{Name: "segment_001.md", Text: "a\nNode-000192 abc\nb\n"}})
		if !ok || r.Failed || !strings.Contains(r.Text, tc.want) {
			t.Fatal(tc, r.Text)
		}
	}
}

func BenchmarkTranscriptLookup(b *testing.B) {
	files := []harnesstranscript.Document{{Name: "segment_001.md", Text: strings.Repeat("node-000000 ref=1234567890abcdef\n", 768) + "node-000192 ref=4705a9cfe2964034\n"}}
	for _, name := range []string{"read", "glob", "grep"} {
		b.Run(name, func(b *testing.B) {
			q := transcriptQuery{Path: harnesstranscript.Mount, Pattern: "node-000192", Mode: "content"}
			if name == "glob" {
				q.Pattern = "segment_*.md"
			}
			if name == "read" {
				q.Path += "/segment_001.md"
				q.Start = 768
			}
			for b.Loop() {
				q.run(context.Background(), name, files)
			}
		})
	}
}
