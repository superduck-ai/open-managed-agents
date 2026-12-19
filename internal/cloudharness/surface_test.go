package cloudharness

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

func TestFoldSurfacePartialCompactionPreservesRetainedTail(t *testing.T) {
	entries := []SequencedEntry{
		{Seq: 1, Kind: EntryKindMessage, Message: UserMessage{Text: "m1"}},
		{Seq: 2, Kind: EntryKindMessage, Message: AssistantMessage{Text: "m2"}},
		{Seq: 3, Kind: EntryKindMessage, Message: UserMessage{Text: "m3"}},
		{Seq: 4, Kind: EntryKindMessage, Message: AssistantMessage{Text: "m4"}},
		{Seq: 5, Kind: EntryKindCompactionCheckpoint, Checkpoint: &CompactionCheckpointPayload{
			CompactedThroughSeq: 2,
			Summary:             "summary 1..2",
		}},
		{Seq: 6, Kind: EntryKindMessage, Message: UserMessage{Text: "m6"}},
	}

	got, err := FoldSurface(entries)
	if err != nil {
		t.Fatalf("FoldSurface: %v", err)
	}
	wantMessages := []Message{
		SummaryMessage("summary 1..2"),
		UserMessage{Text: "m3"},
		AssistantMessage{Text: "m4"},
		UserMessage{Text: "m6"},
	}
	wantSeqs := []int64{2, 3, 4, 6}
	if !reflect.DeepEqual(got.Messages, wantMessages) {
		t.Fatalf("messages = %#v, want %#v", got.Messages, wantMessages)
	}
	if !reflect.DeepEqual(got.EntrySeqs, wantSeqs) {
		t.Fatalf("seqs = %#v, want %#v", got.EntrySeqs, wantSeqs)
	}
	if got.CheckpointSeq != 5 || got.CompactedThroughSeq != 2 || got.TailSeq != 6 {
		t.Fatalf("watermarks = (%d, %d, %d), want (5, 2, 6)", got.CheckpointSeq, got.CompactedThroughSeq, got.TailSeq)
	}
}

func TestRecompactSummaryOnlyPreservesRetainedTail(t *testing.T) {
	entries := []SequencedEntry{
		{Seq: 1, Kind: EntryKindMessage, Message: UserMessage{Text: "m1"}},
		{Seq: 2, Kind: EntryKindMessage, Message: AssistantMessage{Text: "m2"}},
		{Seq: 3, Kind: EntryKindMessage, Message: UserMessage{Text: "m3"}},
		{Seq: 4, Kind: EntryKindMessage, Message: AssistantMessage{Text: "m4"}},
		{Seq: 5, Kind: EntryKindCompactionCheckpoint, Checkpoint: &CompactionCheckpointPayload{
			CompactedThroughSeq: 2,
			Summary:             "summary-v1",
		}},
		{Seq: 6, Kind: EntryKindMessage, Message: UserMessage{Text: "m6"}},
	}

	first, err := FoldSurface(entries)
	if err != nil {
		t.Fatalf("first FoldSurface: %v", err)
	}
	if !reflect.DeepEqual(first.EntrySeqs, []int64{2, 3, 4, 6}) {
		t.Fatalf("first EntrySeqs = %v, want [2 3 4 6]", first.EntrySeqs)
	}

	upToSeq := first.EntrySeqs[0]
	entries = append(entries, SequencedEntry{
		Seq:  7,
		Kind: EntryKindCompactionCheckpoint,
		Checkpoint: &CompactionCheckpointPayload{
			CompactedThroughSeq: upToSeq,
			Summary:             "summary-v2",
		},
	})

	second, err := FoldSurface(entries)
	if err != nil {
		t.Fatalf("second FoldSurface: %v", err)
	}
	wantMessages := []Message{
		SummaryMessage("summary-v2"),
		UserMessage{Text: "m3"},
		AssistantMessage{Text: "m4"},
		UserMessage{Text: "m6"},
	}
	if !reflect.DeepEqual(second.Messages, wantMessages) {
		t.Fatalf("messages after summary-only recompaction = %#v, want %#v", second.Messages, wantMessages)
	}
	if !reflect.DeepEqual(second.EntrySeqs, []int64{2, 3, 4, 6}) || second.CheckpointSeq != 7 || second.CompactedThroughSeq != 2 {
		t.Fatalf("second surface metadata = (seqs=%v, cp=%d, cut=%d)", second.EntrySeqs, second.CheckpointSeq, second.CompactedThroughSeq)
	}
}

func TestFoldSurfaceOverlaysAndTurnDiscarded(t *testing.T) {
	longText := strings.Repeat("a", 200)
	entries := []SequencedEntry{
		{Seq: 1, Kind: EntryKindMessage, TurnUUID: "t1", Message: UserMessage{
			Blocks: []UserContentBlock{
				{Type: "image", FileID: "img0"},
				{Type: "image", FileID: "img1"},
			},
		}},
		{Seq: 2, Kind: EntryKindMessage, TurnUUID: "t1", Message: ToolResult{CallID: "c1", Text: longText}},
		{Seq: 3, Kind: EntryKindMessage, TurnUUID: "t2", Message: UserMessage{Text: "aborted"}},
		{Seq: 4, Kind: EntryKindTurnDiscarded, TurnDiscarded: &TurnDiscardedPayload{TurnUUID: "t2"}},
		{Seq: 5, Kind: EntryKindImageOffload, ImageOffload: &ImageOffloadPayload{Targets: []ImageOffloadTarget{
			{EntrySeq: 1, ImageIndexes: []int{0}},
			{EntrySeq: 3, ImageIndexes: []int{0}},
		}}},
		{Seq: 6, Kind: EntryKindImageOffload, ImageOffload: &ImageOffloadPayload{Targets: []ImageOffloadTarget{
			{EntrySeq: 1, ImageIndexes: []int{0, 1}},
		}}},
		{Seq: 7, Kind: EntryKindToolPrune, ToolPrune: &ToolPrunePayload{Targets: []ToolPruneTarget{
			{EntrySeq: 2, CallID: "c1", HeadChars: 20, TailChars: 10},
		}}},
		{Seq: 8, Kind: EntryKindToolPrune, ToolPrune: &ToolPrunePayload{Targets: []ToolPruneTarget{
			{EntrySeq: 2, CallID: "c1", HeadChars: 12, TailChars: 8},
		}}},
	}

	got, err := FoldSurface(entries)
	if err != nil {
		t.Fatalf("FoldSurface: %v", err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(got.Messages))
	}
	u := got.Messages[0].(UserMessage)
	if !u.Blocks[0].Offloaded || !u.Blocks[1].Offloaded {
		t.Fatalf("expected both images offloaded, got %#v", u.Blocks)
	}
	tr := got.Messages[1].(ToolResult)
	wantPruned, ok := PruneTextWithBudget(longText, DefaultToolPruneMarker, 20, 10)
	if !ok || tr.Text != wantPruned {
		t.Fatalf("pruned text = %q, want %q", tr.Text, wantPruned)
	}
	if len(got.ImageOffloads) != 1 || !reflect.DeepEqual(got.ImageOffloads[0].ImageIndexes, []int{0, 1}) {
		t.Fatalf("active image offloads = %#v", got.ImageOffloads)
	}
	if len(got.ToolPrunes) != 1 || got.ToolPrunes[0].HeadChars != 20 || got.ToolPrunes[0].TailChars != 10 {
		t.Fatalf("active tool prunes = %#v", got.ToolPrunes)
	}
}

func TestFoldSurfaceRejectsInvalidEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []SequencedEntry
		wantErr error
	}{
		{
			name: "non-monotonic seq",
			entries: []SequencedEntry{
				{Seq: 2, Kind: EntryKindMessage, Message: UserMessage{Text: "a"}},
				{Seq: 2, Kind: EntryKindMessage, Message: UserMessage{Text: "b"}},
			},
			wantErr: ErrInvalidEntryOrder,
		},
		{
			name: "checkpoint regresses compacted_through_seq",
			entries: []SequencedEntry{
				{Seq: 1, Kind: EntryKindMessage, Message: UserMessage{Text: "a"}},
				{Seq: 2, Kind: EntryKindMessage, Message: UserMessage{Text: "b"}},
				{Seq: 3, Kind: EntryKindCompactionCheckpoint, Checkpoint: &CompactionCheckpointPayload{CompactedThroughSeq: 2, Summary: "s1"}},
				{Seq: 4, Kind: EntryKindCompactionCheckpoint, Checkpoint: &CompactionCheckpointPayload{CompactedThroughSeq: 1, Summary: "s2"}},
			},
			wantErr: ErrInvalidEntryPayload,
		},
		{
			name: "forward image offload reference",
			entries: []SequencedEntry{
				{Seq: 1, Kind: EntryKindImageOffload, ImageOffload: &ImageOffloadPayload{Targets: []ImageOffloadTarget{{EntrySeq: 2, ImageIndexes: []int{0}}}}},
			},
			wantErr: ErrInvalidEntryPayload,
		},
		{
			name: "forward tool prune reference",
			entries: []SequencedEntry{
				{Seq: 1, Kind: EntryKindToolPrune, ToolPrune: &ToolPrunePayload{Targets: []ToolPruneTarget{{EntrySeq: 1, HeadChars: 4, TailChars: 4}}}},
			},
			wantErr: ErrInvalidEntryPayload,
		},
		{
			name: "unsupported tool prune version",
			entries: []SequencedEntry{
				{Seq: 1, Kind: EntryKindMessage, Message: ToolResult{CallID: "c1", Text: "ok"}},
				{Seq: 2, Kind: EntryKindToolPrune, ToolPrune: &ToolPrunePayload{Targets: []ToolPruneTarget{{EntrySeq: 1, CallID: "c1", HeadChars: 4, TailChars: 4, PrunerVersion: 2}}}},
			},
			wantErr: ErrInvalidEntryPayload,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FoldSurface(tc.entries); !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestFoldSurfaceAlgebraicEquivalenceProperty(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	for trial := range 200 {
		entries := generateRandomTranscript(rng, 25+rng.IntN(40))
		full, err := FoldSurface(entries)
		if err != nil {
			t.Fatalf("trial %d full fold failed: %v", trial, err)
		}

		afterCut := make([]SequencedEntry, 0, len(entries))
		for _, entry := range entries {
			if entry.Seq > full.CompactedThroughSeq {
				afterCut = append(afterCut, entry)
			}
		}
		fromCut, err := FoldSurface(afterCut)
		if err != nil {
			t.Fatalf("trial %d cut fold failed: %v", trial, err)
		}
		assertSurfacesEqual(t, trial, "full vs afterCut", full, fromCut)

		split := 1 + rng.IntN(len(entries))
		prefix, err := FoldSurface(entries[:split])
		if err != nil {
			t.Fatalf("trial %d prefix fold failed: %v", trial, err)
		}
		window := make([]SequencedEntry, 0, len(entries))
		for _, entry := range entries[:split] {
			if entry.Seq > prefix.CompactedThroughSeq {
				window = append(window, entry)
			}
		}
		window = append(window, entries[split:]...)
		incremental, err := FoldSurface(window)
		if err != nil {
			t.Fatalf("trial %d incremental fold failed: %v", trial, err)
		}
		assertSurfacesEqual(t, trial, "full vs incremental", full, incremental)
	}
}

func generateRandomTranscript(rng *rand.Rand, n int) []SequencedEntry {
	entries := make([]SequencedEntry, 0, n)
	var cut int64
	var msgSeqs []int64
	var toolSeqs []int64
	var imgSeqs []int64
	var openTurns []string
	turnCounter := 0

	for seq := int64(1); seq <= int64(n); seq++ {
		roll := rng.IntN(100)
		switch {
		case roll < 45 || len(msgSeqs) == 0:
			turnCounter++
			turnID := fmt.Sprintf("turn-%d", turnCounter)
			openTurns = append(openTurns, turnID)
			entries = append(entries, SequencedEntry{
				Seq:      seq,
				ID:       fmt.Sprintf("e-%d", seq),
				Kind:     EntryKindMessage,
				TurnUUID: turnID,
				TimeMs:   seq * 1000,
				Message: UserMessage{
					Text: fmt.Sprintf("user-%d", seq),
					Blocks: []UserContentBlock{
						{Type: "image", FileID: fmt.Sprintf("img-%d-0", seq)},
						{Type: "image", FileID: fmt.Sprintf("img-%d-1", seq)},
					},
				},
			})
			msgSeqs = append(msgSeqs, seq)
			imgSeqs = append(imgSeqs, seq)
		case roll < 65:
			entries = append(entries, SequencedEntry{
				Seq:    seq,
				ID:     fmt.Sprintf("e-%d", seq),
				Kind:   EntryKindMessage,
				TimeMs: seq * 1000,
				Message: ToolResult{
					CallID: ToolCallID(fmt.Sprintf("call-%d", seq)),
					Text:   strings.Repeat("x", 160),
				},
			})
			msgSeqs = append(msgSeqs, seq)
			toolSeqs = append(toolSeqs, seq)
		case roll < 76 && len(imgSeqs) > 0:
			target := imgSeqs[rng.IntN(len(imgSeqs))]
			entries = append(entries, SequencedEntry{
				Seq:          seq,
				ID:           fmt.Sprintf("e-%d", seq),
				Kind:         EntryKindImageOffload,
				TimeMs:       seq * 1000,
				ImageOffload: &ImageOffloadPayload{Targets: []ImageOffloadTarget{{EntrySeq: target, ImageIndexes: []int{rng.IntN(2)}}}},
			})
		case roll < 86 && len(toolSeqs) > 0:
			target := toolSeqs[rng.IntN(len(toolSeqs))]
			entries = append(entries, SequencedEntry{
				Seq:    seq,
				ID:     fmt.Sprintf("e-%d", seq),
				Kind:   EntryKindToolPrune,
				TimeMs: seq * 1000,
				ToolPrune: &ToolPrunePayload{Targets: []ToolPruneTarget{{
					EntrySeq:  target,
					HeadChars: 10 + rng.IntN(20),
					TailChars: 5 + rng.IntN(15),
				}}},
			})
		case roll < 93 && len(openTurns) > 0:
			turnID := openTurns[rng.IntN(len(openTurns))]
			entries = append(entries, SequencedEntry{
				Seq:           seq,
				ID:            fmt.Sprintf("e-%d", seq),
				Kind:          EntryKindTurnDiscarded,
				TimeMs:        seq * 1000,
				TurnDiscarded: &TurnDiscardedPayload{TurnUUID: turnID},
			})
		default:
			newCut := cut
			if seq > 1 && seq-1 > cut {
				newCut = cut + int64(rng.IntN(int(seq-cut)))
			}
			cut = newCut
			entries = append(entries, SequencedEntry{
				Seq:    seq,
				ID:     fmt.Sprintf("e-%d", seq),
				Kind:   EntryKindCompactionCheckpoint,
				TimeMs: seq * 1000,
				Checkpoint: &CompactionCheckpointPayload{
					CompactedThroughSeq: cut,
					Summary:             fmt.Sprintf("summary-%d-cut-%d", seq, cut),
				},
			})
		}
	}
	return entries
}

func assertSurfacesEqual(t *testing.T, trial int, label string, a, b Surface) {
	t.Helper()
	if !reflect.DeepEqual(a.Messages, b.Messages) {
		t.Fatalf("trial %d (%s): messages mismatch\n a=%#v\n b=%#v", trial, label, a.Messages, b.Messages)
	}
	if !reflect.DeepEqual(a.EntrySeqs, b.EntrySeqs) {
		t.Fatalf("trial %d (%s): seqs mismatch %v vs %v", trial, label, a.EntrySeqs, b.EntrySeqs)
	}
	if a.CheckpointSeq != b.CheckpointSeq || a.CompactedThroughSeq != b.CompactedThroughSeq || a.TailSeq != b.TailSeq {
		t.Fatalf("trial %d (%s): watermarks (%d,%d,%d) vs (%d,%d,%d)",
			trial, label,
			a.CheckpointSeq, a.CompactedThroughSeq, a.TailSeq,
			b.CheckpointSeq, b.CompactedThroughSeq, b.TailSeq)
	}
	if !reflect.DeepEqual(a.ImageOffloads, b.ImageOffloads) {
		t.Fatalf("trial %d (%s): image offloads mismatch %#v vs %#v", trial, label, a.ImageOffloads, b.ImageOffloads)
	}
	if !reflect.DeepEqual(a.ToolPrunes, b.ToolPrunes) {
		t.Fatalf("trial %d (%s): tool prunes mismatch %#v vs %#v", trial, label, a.ToolPrunes, b.ToolPrunes)
	}
}
