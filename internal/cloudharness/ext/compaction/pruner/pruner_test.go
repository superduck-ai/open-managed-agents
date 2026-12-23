package pruner_test

import (
	"errors"
	"strings"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/pruner"
)

func intPtr(v int) *int {
	return &v
}

func smallPruner(t *testing.T) *pruner.Pruner {
	t.Helper()
	p, err := pruner.New(pruner.Config{
		ThresholdChars: intPtr(50),
		HeadChars:      intPtr(4),
		TailChars:      intPtr(3),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestToolResultPrunerRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  pruner.Config
		want string
	}{
		{
			name: "zero threshold",
			cfg:  pruner.Config{ThresholdChars: intPtr(0)},
			want: "thresholdChars",
		},
		{
			name: "negative head",
			cfg:  pruner.Config{HeadChars: intPtr(-1)},
			want: "headChars",
		},
		{
			name: "negative tail",
			cfg:  pruner.Config{TailChars: intPtr(-2)},
			want: "tailChars",
		},
		{
			name: "output budget exceeds threshold",
			cfg: pruner.Config{
				ThresholdChars: intPtr(50),
				HeadChars:      intPtr(20),
				TailChars:      intPtr(20),
			},
			want: "headChars + marker + tailChars",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pruner.ResolveConfig(tc.cfg)
			if !errors.Is(err, pruner.ErrInvalidConfig) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ResolveConfig(%+v) err = %v, want %q", tc.cfg, err, tc.want)
			}
		})
	}
}

func TestToolResultPrunerResolvesDetachedDefaults(t *testing.T) {
	defaults := pruner.DefaultConfig()
	if defaults.ThresholdChars != 8192 || defaults.HeadChars != 4096 || defaults.TailChars != 1024 {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
	head := 20
	raw := pruner.Config{
		ThresholdChars: intPtr(100),
		HeadChars:      &head,
		TailChars:      intPtr(10),
	}
	resolved, err := pruner.ResolveConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	head = 1
	if resolved != (pruner.ResolvedConfig{ThresholdChars: 100, HeadChars: 20, TailChars: 10}) {
		t.Fatalf("resolved = %+v", resolved)
	}
}

func TestToolResultPrunerTransformsContentSafely(t *testing.T) {
	p := smallPruner(t)

	if got := pruner.CodePointLength("a😀b"); got != 3 {
		t.Fatalf("CodePointLength(a😀b) = %d, want 3", got)
	}
	blocks := []harness.UserContentBlock{
		{Type: "text", Text: "a😀b"},
		{Type: "image", MediaType: "image/png", Data: "not-measured"},
	}
	if got := p.MeasureBlocks(blocks); got != 3 {
		t.Fatalf("MeasureBlocks = %d, want 3", got)
	}
	if pruned, changed := p.PruneBlocks(blocks); changed || pruned != nil {
		t.Fatalf("within threshold should not prune: (%+v, %t)", pruned, changed)
	}

	emojiInput := strings.Repeat("😀", 60)
	prunedEmoji, changed := p.PruneText(emojiInput)
	if !changed {
		t.Fatal("expected emoji input to be pruned")
	}
	wantEmoji := strings.Repeat("😀", 4) + pruner.Marker + strings.Repeat("😀", 3)
	if prunedEmoji != wantEmoji {
		t.Fatalf("prunedEmoji = %q, want %q", prunedEmoji, wantEmoji)
	}
	if pruner.CodePointLength(prunedEmoji) > 50 || strings.ContainsRune(prunedEmoji, '\uFFFD') {
		t.Fatalf("pruned emoji invalid or above threshold: %q", prunedEmoji)
	}

	img1 := harness.UserContentBlock{Type: "image", MediaType: "image/png", FileID: "f1"}
	img2 := harness.UserContentBlock{Type: "image", MediaType: "image/png", FileID: "f2"}
	prunedBlocks, changed := p.PruneBlocks([]harness.UserContentBlock{
		{Type: "text", Text: strings.Repeat("A", 40)},
		img1,
		{Type: "text", Text: strings.Repeat("B", 30)},
		img2,
		{Type: "text", Text: strings.Repeat("C", 30)},
	})
	if !changed {
		t.Fatal("expected multi-block content to prune")
	}
	if len(prunedBlocks) != 4 ||
		prunedBlocks[0].Text != "AAAA"+pruner.Marker ||
		prunedBlocks[1] != img1 ||
		prunedBlocks[2] != img2 ||
		prunedBlocks[3].Text != "CCC" {
		t.Fatalf("unexpected prunedBlocks: %+v", prunedBlocks)
	}
	if p.MeasureBlocks(prunedBlocks) > 50 {
		t.Fatalf("prunedBlocks length %d > 50", p.MeasureBlocks(prunedBlocks))
	}

	zeroPruner, err := pruner.New(pruner.Config{
		ThresholdChars: intPtr(pruner.CodePointLength(pruner.Marker)),
		HeadChars:      intPtr(0),
		TailChars:      intPtr(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	zeroOut, changed := zeroPruner.PruneText(strings.Repeat("x", 100))
	if !changed || zeroOut != pruner.Marker {
		t.Fatalf("zero head/tail output = (%q, %t), want (%q, true)", zeroOut, changed, pruner.Marker)
	}
}

func TestToolResultPrunerPreservesOffloadedImageAndConvergesInOnePass(t *testing.T) {
	p := smallPruner(t)

	original := []harness.Message{harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ToolCallAssistantBlock(harness.ToolCall{ID: "a", Name: "bash",
			Arguments: "{}"}),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "b", Name: "bash",
			Arguments: "{}",
		}),
		harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c", Name: "bash", Arguments: "{}"})}),

		harness.ToolResult{
			CallID: "a",
			Text:   strings.Repeat("A", 100),
			Failed: true,
			Media:  []harness.ToolMedia{{MediaType: "image/png", Data: "imgA", Offloaded: true}},
		},
		harness.ToolResult{
			CallID: "b",
			Text:   "short",
		},
		harness.ToolResult{
			CallID: "c",
			Text:   strings.Repeat("C", 80),
		},
	}

	firstHistory, first := p.PruneHistory(original)
	if len(first.Pruned) != 2 || first.Pruned[0].CallID != "a" || first.Pruned[1].CallID != "c" {
		t.Fatalf("unexpected first prune entries: %+v", first.Pruned)
	}
	wantRemoved := (first.Pruned[0].CharsBefore - first.Pruned[0].CharsAfter) + (first.Pruned[1].CharsBefore - first.Pruned[1].CharsAfter)
	if first.CharsRemoved != wantRemoved || first.CharsRemoved <= 0 {
		t.Fatalf("charsRemoved = %d, want %d", first.CharsRemoved, wantRemoved)
	}
	if first.Pruned[0].ShadowedTokens != harness.EstimateMessageTokens(original[1]) {
		t.Fatalf("shadowedTokens = %d, want %d", first.Pruned[0].ShadowedTokens, harness.EstimateMessageTokens(original[1]))
	}
	if original[1].(harness.ToolResult).Text != strings.Repeat("A", 100) {
		t.Fatal("PruneHistory mutated original history")
	}
	prunedA := firstHistory[1].(harness.ToolResult)
	if !prunedA.Failed || len(prunedA.Media) != 1 || !prunedA.Media[0].Offloaded {
		t.Fatalf("pruned tool result lost failed/offloaded media metadata: %+v", prunedA)
	}
	if firstHistory[2].(harness.ToolResult).Text != "short" {
		t.Fatalf("short tool result was unexpectedly modified: %+v", firstHistory[2])
	}

	secondHistory, second := p.PruneHistory(firstHistory)
	if len(second.Pruned) != 0 || second.CharsRemoved != 0 {
		t.Fatalf("second prune should be a no-op: %+v", second)
	}
	if secondHistory[1].(harness.ToolResult).Text != prunedA.Text {
		t.Fatal("second prune altered already-pruned result")
	}
}
