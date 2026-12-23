package db

import (
	"reflect"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

func TestHarnessRestoreCheckpointSource(t *testing.T) {
	raw := "quoted <compacted-summary> inside an ordinary summary"
	if got := HarnessSummaryMessage(raw); got.Source != nil || got.Text != harness.SummaryMessage(raw).Text {
		t.Errorf("misclassified quoted marker: %+v", got)
	}
	want := compaction.CheckpointMessage("summary", "cmp", "")
	entries := []harness.SequencedEntry{
		{Seq: 2, Kind: harness.EntryKindMessage, Message: harness.UserMessage{Text: "retained"}},
		{Seq: 3, Kind: harness.EntryKindCompactionCheckpoint, Checkpoint: &harness.CompactionCheckpointPayload{Summary: want.Text, CompactionID: "cmp", CompactedThroughSeq: 1}},
	}
	got, err := harness.FoldSurfaceWithSummaryFormatter(entries, HarnessSummaryMessage)
	if err != nil || !reflect.DeepEqual(got.Messages, []harness.Message{want, entries[0].Message}) {
		t.Fatalf("restored %+v, err %v", got.Messages, err)
	}
}

func TestHarnessRestoreRejectsInconsistentWatermarks(t *testing.T) {
	entries := []harness.SequencedEntry{
		{Seq: 2, Kind: harness.EntryKindMessage, Message: harness.UserMessage{Text: "tail"}},
		{Seq: 3, Kind: harness.EntryKindCompactionCheckpoint, Checkpoint: &harness.CompactionCheckpointPayload{Summary: "s", CompactedThroughSeq: 1}},
	}
	for _, wm := range []harness.HistoryWatermark{
		{TailSeq: 3, CheckpointSeq: 2, CompactedThroughSeq: 1},
		{TailSeq: 3, CheckpointSeq: 3},
		{TailSeq: 4, CheckpointSeq: 3, CompactedThroughSeq: 1},
	} {
		if _, err := wm.RestoreSurface(entries, HarnessSummaryMessage); err == nil {
			t.Fatalf("accepted %+v", wm)
		}
	}
	row := harnessSequencedEntryRow{EntrySeq: 3, EntryKind: string(harness.EntryKindCompactionCheckpoint), EntryData: `{"summary":"s","compacted_through_seq":1,"compaction_id":"first"}`}
	if _, err := matchCompactionCheckpointRow(row, "second", "s", 1); err == nil {
		t.Fatal("accepted mismatched checkpoint ID")
	}
	if _, err := matchCompactionCheckpointRow(row, "first", "s", 1); err != nil {
		t.Fatal(err)
	}
}
