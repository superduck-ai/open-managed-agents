package db

import "testing"

func TestBoundedBatchEnd(t *testing.T) {
	sizes := []harnessTranscriptEntrySizeRow{
		{EntrySeq: 1, DataBytes: 100},
		{EntrySeq: 2, DataBytes: 200},
		{EntrySeq: 3, DataBytes: 300},
	}
	if got := boundedBatchEnd(sizes, 300); got != 2 {
		t.Fatalf("exact budget end = %d, want 2", got)
	}
	if got := boundedBatchEnd(sizes, 299); got != 1 {
		t.Fatalf("below second budget end = %d, want 1", got)
	}
	if got := boundedBatchEnd(sizes, 600); got != 3 {
		t.Fatalf("full budget end = %d, want 3", got)
	}
	if got := boundedBatchEnd(sizes, 50); got != 1 {
		t.Fatalf("oversized first entry end = %d, want 1", got)
	}
}
