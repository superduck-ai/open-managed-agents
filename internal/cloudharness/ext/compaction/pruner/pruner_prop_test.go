package pruner

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func deepCloneMessages(history []harness.Message) []harness.Message {
	out := make([]harness.Message, len(history))
	for i, msg := range history {
		switch m := msg.(type) {
		case harness.UserMessage:
			cp := m
			cp.Blocks = slices.Clone(m.Blocks)
			out[i] = cp
		case harness.AssistantMessage:
			cp := harness.NewAssistantMessage(m.ContentBlocks())
			cp.Interrupted = m.Interrupted
			out[i] = cp
		case harness.ToolResult:
			cp := m
			cp.Media = slices.Clone(m.Media)
			out[i] = cp
		default:
			out[i] = msg
		}
	}
	return out
}

func drawUnicodeText(t *rapid.T, minLen, maxLen int) string {
	alphabet := []rune{'a', 'Z', '0', '\n', '中', '文', '🚀', 'é', '∑'}
	length := rapid.IntRange(minLen, maxLen).Draw(t, "text_len")
	runes := make([]rune, length)
	for i := range length {
		runes[i] = rapid.SampledFrom(alphabet).Draw(t, "r")
	}
	return string(runes)
}

func drawValidPruner(t *rapid.T) (*Pruner, ResolvedConfig) {
	markerLen := CodePointLength(Marker)
	head := rapid.IntRange(0, 40).Draw(t, "head")
	tail := rapid.IntRange(0, 40).Draw(t, "tail")
	extra := rapid.IntRange(0, 40).Draw(t, "extra")
	threshold := head + markerLen + tail + extra
	p, err := New(Config{
		ThresholdChars: &threshold,
		HeadChars:      &head,
		TailChars:      &tail,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	return p, p.Config()
}

func TestPropResolveConfigInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		threshold := rapid.IntRange(-10, 500).Draw(t, "threshold")
		head := rapid.IntRange(-10, 500).Draw(t, "head")
		tail := rapid.IntRange(-10, 500).Draw(t, "tail")

		resolved, err := ResolveConfig(Config{
			ThresholdChars: &threshold,
			HeadChars:      &head,
			TailChars:      &tail,
		})
		markerLen := CodePointLength(Marker)
		shouldSucceed := threshold > 0 && head >= 0 && tail >= 0 && head+markerLen+tail <= threshold
		if shouldSucceed && err != nil {
			t.Fatalf("expected valid config (%d,%d,%d), got error: %v", threshold, head, tail, err)
		}
		if !shouldSucceed && err == nil {
			t.Fatalf("expected error for invalid config (%d,%d,%d), got %+v", threshold, head, tail, resolved)
		}
	})
}

func TestPropPruneTextUnicodeAndIdempotency(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p, cfg := drawValidPruner(t)
		text := drawUnicodeText(t, 0, cfg.ThresholdChars+120)
		runes := []rune(text)

		pruned, ok := p.PruneText(text)
		if len(runes) <= cfg.ThresholdChars {
			if ok || pruned != "" {
				t.Fatalf("text len %d <= threshold %d should not prune, got ok=%v", len(runes), cfg.ThresholdChars, ok)
			}
			return
		}
		if !ok {
			t.Fatalf("text len %d > threshold %d must prune, got ok=false", len(runes), cfg.ThresholdChars)
		}
		if !utf8.ValidString(pruned) {
			t.Fatalf("pruned output is invalid UTF-8")
		}
		want := string(runes[:cfg.HeadChars]) + Marker
		if cfg.TailChars > 0 {
			want += string(runes[len(runes)-cfg.TailChars:])
		}
		if pruned != want {
			t.Fatalf("PruneText mismatch: got %q, want %q", pruned, want)
		}
		if _, secondOK := p.PruneText(pruned); secondOK {
			t.Fatalf("PruneText is not idempotent: second prune returned true")
		}
	})
}

func TestPropPruneBlocksPreservesNonTextAndIdempotency(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p, cfg := drawValidPruner(t)
		numBlocks := rapid.IntRange(1, 8).Draw(t, "num_blocks")
		blocks := make([]harness.UserContentBlock, numBlocks)
		var wantNonText []harness.UserContentBlock
		for i := range numBlocks {
			if rapid.Bool().Draw(t, "is_text") {
				blocks[i] = harness.UserContentBlock{
					Type: "text",
					Text: drawUnicodeText(t, 0, cfg.ThresholdChars/2+40),
				}
			} else {
				blk := harness.UserContentBlock{
					Type: "image",
					Text: fmt.Sprintf("img-%d", i),
				}
				blocks[i] = blk
				wantNonText = append(wantNonText, blk)
			}
		}
		beforeChars := p.MeasureBlocks(blocks)
		pruned, ok := p.PruneBlocks(blocks)
		if beforeChars <= cfg.ThresholdChars {
			if ok || pruned != nil {
				t.Fatalf("blocks chars %d <= threshold %d should not prune", beforeChars, cfg.ThresholdChars)
			}
			return
		}
		if !ok {
			t.Fatalf("blocks chars %d > threshold %d should prune", beforeChars, cfg.ThresholdChars)
		}
		afterChars := p.MeasureBlocks(pruned)
		if afterChars >= beforeChars {
			t.Fatalf("PruneBlocks did not shrink: after=%d >= before=%d", afterChars, beforeChars)
		}
		var gotNonText []harness.UserContentBlock
		hasMarker := false
		var beforeBuilder, afterBuilder strings.Builder
		for _, blk := range blocks {
			if blk.Type == "text" {
				beforeBuilder.WriteString(blk.Text)
			}
		}
		for _, blk := range pruned {
			if blk.Type != "text" {
				gotNonText = append(gotNonText, blk)
			} else {
				if strings.Contains(blk.Text, Marker) {
					hasMarker = true
				}
				afterBuilder.WriteString(blk.Text)
			}
		}
		if !reflect.DeepEqual(gotNonText, wantNonText) {
			t.Fatalf("non-text blocks altered: got %+v, want %+v", gotNonText, wantNonText)
		}
		if !hasMarker {
			t.Fatalf("pruned blocks missing Marker")
		}
		beforeRunes := []rune(beforeBuilder.String())
		afterRunes := []rune(afterBuilder.String())
		if string(afterRunes[:cfg.HeadChars]) != string(beforeRunes[:cfg.HeadChars]) {
			t.Fatalf("PruneBlocks head prefix mismatch")
		}
		if cfg.TailChars > 0 && string(afterRunes[len(afterRunes)-cfg.TailChars:]) != string(beforeRunes[len(beforeRunes)-cfg.TailChars:]) {
			t.Fatalf("PruneBlocks tail suffix mismatch")
		}
		if _, secondOK := p.PruneBlocks(pruned); secondOK {
			t.Fatalf("PruneBlocks is not idempotent")
		}
	})
}

func TestPropPruneHistoryPreservesPairingAndImmutability(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p, cfg := drawValidPruner(t)
		turns := rapid.IntRange(1, 5).Draw(t, "turns")
		history := make([]harness.Message, 0, turns*3)
		for i := range turns {
			history = append(history, harness.UserMessage{
				Text: drawUnicodeText(t, 0, cfg.ThresholdChars+60),
			})
			callID := harness.ToolCallID(fmt.Sprintf("call-%d", i))
			history = append(history, harness.NewAssistantMessage([]harness.
				AssistantBlock{harness.
				TextAssistantBlock(drawUnicodeText(t, 0, cfg.ThresholdChars+
					60)), harness.ToolCallAssistantBlock(harness.
				ToolCall{ID: callID,
				Name: "bash", Arguments: "{}"})}),
			)
			history = append(history, harness.ToolResult{
				CallID: callID,
				Text:   drawUnicodeText(t, 0, cfg.ThresholdChars+120),
				Failed: rapid.Bool().Draw(t, "failed"),
			})
		}
		orig := deepCloneMessages(history)

		markerLen := CodePointLength(Marker)
		expectedPruned := 0
		expectedCharsRemoved := 0
		expectedTexts := make(map[int]string)
		for i, msg := range orig {
			tr, ok := msg.(harness.ToolResult)
			if !ok {
				continue
			}
			runes := []rune(tr.Text)
			if len(runes) > cfg.ThresholdChars {
				expectedPruned++
				want := string(runes[:cfg.HeadChars]) + Marker
				if cfg.TailChars > 0 {
					want += string(runes[len(runes)-cfg.TailChars:])
				}
				expectedTexts[i] = want
				expectedCharsRemoved += len(runes) - (cfg.HeadChars + markerLen + cfg.TailChars)
			} else {
				expectedTexts[i] = tr.Text
			}
		}

		next, res := p.PruneHistory(history)
		if !reflect.DeepEqual(history, orig) {
			t.Fatalf("PruneHistory mutated input slice")
		}
		if len(next) != len(orig) {
			t.Fatalf("PruneHistory changed message count: %d -> %d", len(orig), len(next))
		}
		if len(res.Pruned) != expectedPruned {
			t.Fatalf("PruneHistory pruned %d tool results, want %d", len(res.Pruned), expectedPruned)
		}
		if res.CharsRemoved != expectedCharsRemoved {
			t.Fatalf("PruneHistory CharsRemoved=%d, want %d", res.CharsRemoved, expectedCharsRemoved)
		}
		var sumRemoved int
		for _, item := range res.Pruned {
			if item.CharsAfter >= item.CharsBefore {
				t.Fatalf("pruned item did not shrink: %+v", item)
			}
			sumRemoved += item.CharsBefore - item.CharsAfter
		}
		if sumRemoved != res.CharsRemoved {
			t.Fatalf("CharsRemoved=%d != sum(%d)", res.CharsRemoved, sumRemoved)
		}
		for i := range orig {
			switch o := orig[i].(type) {
			case harness.UserMessage:
				if !reflect.DeepEqual(next[i], o) {
					t.Fatalf("UserMessage at %d was modified", i)
				}
			case harness.AssistantMessage:
				if !reflect.DeepEqual(next[i], o) {
					t.Fatalf("AssistantMessage at %d was modified", i)
				}
			case harness.ToolResult:
				got, ok := next[i].(harness.ToolResult)
				if !ok || got.CallID != o.CallID || got.Failed != o.Failed || got.Text != expectedTexts[i] {
					t.Fatalf("ToolResult at %d mismatch: got %+v, want CallID=%s Failed=%v Text=%q", i, next[i], o.CallID, o.Failed, expectedTexts[i])
				}
			}
		}

		_, res2 := p.PruneHistory(next)
		if len(res2.Pruned) != 0 || res2.CharsRemoved != 0 {
			t.Fatalf("PruneHistory is not idempotent: second run pruned %+v", res2)
		}
	})
}
