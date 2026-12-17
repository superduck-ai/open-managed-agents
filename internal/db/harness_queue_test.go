package db

import "testing"

func TestQueuedRecoveryScope(t *testing.T) {
	row := harnessTurnRow{State: "running", UUID: "turn"}
	input := HarnessTurnDelivery{InputUUID: "turn", FromTurnsQueue: true}
	for _, d := range []HarnessTurnDelivery{
		{InputUUID: "turn"},
		{InputUUID: "other", FromTurnsQueue: true},
		{InputUUID: "turn", FromTurnsQueue: true, TaskUUID: "task"},
		{InputUUID: "turn", FromTurnsQueue: true, ToolUUID: "tool"},
		{InputUUID: "turn", FromTurnsQueue: true, Kind: HarnessTurnRecovery},
	} {
		if row.needsQueuedRecovery(d) {
			t.Fatalf("unexpected queue recovery for %+v", d)
		}
	}
	wake := "turn"
	for _, r := range []harnessTurnRow{
		{UUID: "turn", State: "pending"},
		{UUID: "turn", State: "running", TaskKind: HarnessToolTask},
		{UUID: "turn", State: "running", ResumeInputUUID: &wake},
		{UUID: "turn", State: "running", ModelLeaseMS: 1},
		{UUID: "turn", State: "running", TurnLeaseMS: 1},
	} {
		if r.needsQueuedRecovery(input) {
			t.Fatal("unexpected queue recovery")
		}
	}
	if !row.needsQueuedRecovery(input) {
		t.Fatal("missing recovery")
	}
}
