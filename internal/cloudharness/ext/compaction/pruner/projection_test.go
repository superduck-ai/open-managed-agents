package pruner_test

import (
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
)

func TestProjectionEngineReplaysDeterministicallyAndPreservesUnmatched(t *testing.T) {
	engine := pruner.NewProjectionEngine(pruner.ProjectionOptions{})
	originalText := strings.Repeat("H", 20) + strings.Repeat("M", 200) + strings.Repeat("T", 10)
	history := []harness.Message{
		harness.UserMessage{Text: "run command"},
		harness.ToolResult{
			CallID: "call_1",
			Text:   originalText,
			Failed: true,
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "img"}},
		},
		harness.ToolResult{
			CallID: "call_2",
			Text:   strings.Repeat("Z", 120),
		},
		harness.ToolResult{
			CallID: "call_3",
			Text:   strings.Repeat("Q", 120),
		},
	}

	fast := engine.Project("thread-1", history)
	if &fast[0] != &history[0] {
		t.Fatal("expected zero-copy fast path when thread has no recorded targets")
	}

	engine.ReplaceRecorded("thread-1", []pruner.ProjectionTarget{
		{MessageIndex: 1, CallID: "call_1", HeadChars: 10, TailChars: 5},
		{MessageIndex: 2, CallID: "wrong_call", HeadChars: 10, TailChars: 5},
	})

	projected := engine.Project("thread-1", history)
	if &projected[0] == &history[0] {
		t.Fatal("expected copy-on-write slice when projection modifies history")
	}
	if history[1].(harness.ToolResult).Text != originalText {
		t.Fatal("projection mutated original history")
	}

	got1 := projected[1].(harness.ToolResult)
	want1 := strings.Repeat("H", 10) + pruner.Marker + strings.Repeat("T", 5)
	if got1.Text != want1 || !got1.Failed || len(got1.Media) != 1 {
		t.Fatalf("projected[1] = %+v, want text %q", got1, want1)
	}
	if projected[2].(harness.ToolResult).Text != strings.Repeat("Z", 120) {
		t.Fatalf("mismatched call_id should not be pruned: %+v", projected[2])
	}

	replayed := engine.Project("thread-1", projected)
	if &replayed[0] != &projected[0] {
		t.Fatal("re-projecting already pruned history should be a zero-copy no-op")
	}

	engine.Record("thread-1", []pruner.ProjectionTarget{
		{MessageIndex: 1, CallID: "call_1", HeadChars: 2, TailChars: 2},
		{MessageIndex: 3, CallID: "call_3", HeadChars: 4, TailChars: 3},
	})
	merged := engine.Project("thread-1", history)
	if merged[1].(harness.ToolResult).Text != want1 {
		t.Fatalf("existing target budget must be preserved for cache stability: got %q", merged[1].(harness.ToolResult).Text)
	}
	want3 := "QQQQ" + pruner.Marker + "QQQ"
	if merged[3].(harness.ToolResult).Text != want3 {
		t.Fatalf("merged[3] = %q, want %q", merged[3].(harness.ToolResult).Text, want3)
	}

	engine.Reset("thread-1")
	afterReset := engine.Project("thread-1", history)
	if &afterReset[0] != &history[0] {
		t.Fatal("after reset, projection should return original history without copying")
	}
}

func TestProjectionEngineIsolatesActiveThread(t *testing.T) {
	engine := pruner.NewProjectionEngine(pruner.ProjectionOptions{})
	original := strings.Repeat("x", 100)
	history := []harness.Message{
		harness.ToolResult{CallID: "c", Text: original},
	}
	engine.ReplaceRecorded("t-1", []pruner.ProjectionTarget{
		{MessageIndex: 0, CallID: "c", HeadChars: 4, TailChars: 3},
	})
	inactive := engine.Project("t-other", history)
	if &inactive[0] != &history[0] {
		t.Fatal("inactive thread should reuse original history slice without copying")
	}
	engine.ReplaceRecorded("t-2", []pruner.ProjectionTarget{
		{MessageIndex: 0, CallID: "c", HeadChars: 2, TailChars: 2},
	})
	replaced := engine.Project("t-1", history)
	if replaced[0].(harness.ToolResult).Text != original {
		t.Fatal("switching active thread should replace previous thread state")
	}
	engine.Reset("t-1")
	kept := engine.Project("t-2", history)
	if kept[0].(harness.ToolResult).Text != "xx"+pruner.Marker+"xx" {
		t.Fatalf("resetting non-active thread must not clear t-2: %q", kept[0].(harness.ToolResult).Text)
	}
}

func BenchmarkPruneTextWithBudgetLargeLog(b *testing.B) {
	text := strings.Repeat("A", 512*1024)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, changed := pruner.PruneTextWithBudget(text, pruner.DefaultHeadChars, pruner.DefaultTailChars)
		if !changed || len(out) == 0 {
			b.Fatal("expected pruned output")
		}
	}
}

func BenchmarkProjectionEngineFastPath(b *testing.B) {
	engine := pruner.NewProjectionEngine(pruner.ProjectionOptions{})
	history := make([]harness.Message, 200)
	for i := range history {
		history[i] = harness.UserMessage{Text: "message"}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got := engine.Project("untracked-thread", history)
		if len(got) != len(history) {
			b.Fatal("unexpected history length")
		}
	}
}
