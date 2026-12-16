package db

import (
	"testing"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessToolEventDuringPendingWake(t *testing.T) {
	ref := HarnessTurnRef{UUID: uuid.NewString(), SessionUUID: uuid.NewString(), ThreadUUID: uuid.NewString()}
	wakeUUID := uuid.NewString()
	row := harnessTurnRow{
		State: "pending", WakePending: true, ResumeInputKind: HarnessToolResult, ResumeInputUUID: &wakeUUID,
	}
	for _, state := range []string{HarnessToolDispatchCancelled, HarnessToolDispatchPendingApproval, HarnessToolDispatchStaged} {
		if status, wake := classifyHarnessToolEvent(row, ref, harnessToolRow{DispatchState: state}); status != HarnessToolEventIgnored || wake != nil {
			t.Fatalf("%s tool = %s, %+v", state, status, wake)
		}
	}
	tool := harnessToolRow{UUID: uuid.NewString(), Pool: sessioncontract.HarnessToolPoolSandbox}
	if status, wake := classifyHarnessToolEvent(row, ref, tool); status != HarnessToolEventReady || wake != nil {
		t.Fatalf("unsettled sibling = %s, %+v, want ready", status, wake)
	}
	empty := ""
	tool.Result = &empty
	want := HarnessWake{Turn: ref, InputUUID: wakeUUID, Kind: HarnessToolResult}
	if status, wake := classifyHarnessToolEvent(row, ref, tool); status != HarnessToolEventNeedsWake || wake == nil || *wake != want {
		t.Fatalf("settled replay = %s, %+v, want %+v", status, wake, want)
	}
	row.WakePending = false
	if status, wake := classifyHarnessToolEvent(row, ref, tool); status != HarnessToolEventIgnored || wake != nil {
		t.Fatalf("published replay = %s, %+v, want ignored", status, wake)
	}
}
