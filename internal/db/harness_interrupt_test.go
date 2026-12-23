package db

import (
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

func TestOrderHarnessInterruptEventsPlacesSettledUserMessageFirst(t *testing.T) {
	interrupt := SessionEvent{ExternalID: "sevt_interrupt", EventType: "user.interrupt"}
	childIdle := SessionEvent{ExternalID: "sevt_child_idle", EventType: "session.thread_status_idle"}
	settledMsg := SessionEvent{ExternalID: "sevt_user_msg", EventType: "user.message"}
	primaryIdle := SessionEvent{ExternalID: "sevt_primary_idle", EventType: "session.status_idle"}

	got := orderHarnessInterruptEvents(interrupt, []SessionEvent{childIdle}, []SessionEvent{settledMsg, primaryIdle})
	want := []string{"sevt_user_msg", "sevt_interrupt", "sevt_child_idle", "sevt_primary_idle"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i].ExternalID != id {
			t.Fatalf("got[%d] = %q, want %q", i, got[i].ExternalID, id)
		}
	}
}

func TestMatchedInterruptedPrefix(t *testing.T) {
	row := harnessTurnRow{
		UUID:        "turn-1",
		ThreadUUID:  "thread-1",
		State:       "running",
		WorkerEpoch: 4,
	}
	legacy := &HarnessInterruptedPreview{
		TurnUUID:    "turn-1",
		ThreadUUID:  "thread-1",
		WorkerEpoch: 4,
		Text:        "hello prefix",
	}
	gotLegacy := matchedInterruptedPrefix(legacy, row).Message.Blocks
	if len(gotLegacy) != 1 || gotLegacy[0].Type != harness.AssistantBlockTypeText || gotLegacy[0].Text != "hello prefix" {
		t.Fatalf("matchedInterruptedPrefix(legacy) = %+v, want single text block", gotLegacy)
	}
	structured := &HarnessInterruptedPreview{
		TurnUUID:    "turn-1",
		ThreadUUID:  "thread-1",
		WorkerEpoch: 4,
		Text:        "part 1\npart 2",
		Blocks: []HarnessInterruptedBlock{
			{Index: 0, Type: harness.AssistantBlockTypeReasoning, Text: "thinking prefix"},
			{Index: 1, Type: harness.AssistantBlockTypeText, Text: "   \n "},
			{Index: 2, Type: harness.AssistantBlockTypeText, Text: "part 1"},
			{Index: 3, Type: harness.AssistantBlockTypeToolCall, Text: "ignored"},
			{Index: 4, Type: harness.AssistantBlockTypeText, Text: "part 2"},
		},
	}
	gotStructured := matchedInterruptedPrefix(structured, row).Message.Blocks
	if len(gotStructured) != 3 ||
		gotStructured[0].Type != harness.AssistantBlockTypeReasoning || gotStructured[0].Reasoning.Text != "thinking prefix" ||
		gotStructured[1].Type != harness.AssistantBlockTypeText || gotStructured[1].Text != "part 1" ||
		gotStructured[2].Type != harness.AssistantBlockTypeText || gotStructured[2].Text != "part 2" {
		t.Fatalf("matchedInterruptedPrefix(structured) = %+v", gotStructured)
	}
	if got := matchedInterruptedPrefix(&HarnessInterruptedPreview{TurnUUID: "turn-1", Text: "   \n\t "}, row); len(got.Message.Blocks) != 0 {
		t.Fatalf("whitespace preview should be ignored, got %+v", got)
	}
	if got := matchedInterruptedPrefix(&HarnessInterruptedPreview{TurnUUID: "turn-2", ThreadUUID: "thread-1", WorkerEpoch: 4, Text: "x"}, row); len(got.Message.Blocks) != 0 {
		t.Fatalf("mismatched turn should be ignored, got %+v", got)
	}
	if got := matchedInterruptedPrefix(&HarnessInterruptedPreview{TurnUUID: "turn-1", ThreadUUID: "thread-1", WorkerEpoch: 5, Text: "x"}, row); len(got.Message.Blocks) != 0 {
		t.Fatalf("mismatched epoch should be ignored, got %+v", got)
	}
	toolRow := row
	toolRow.TaskKind = HarnessToolTask
	if got := matchedInterruptedPrefix(legacy, toolRow); len(got.Message.Blocks) != 0 {
		t.Fatalf("tool task should ignore preview, got %+v", got)
	}
}

func TestHarnessInterruptedToolHistoryTextDistinguishesDispatchState(t *testing.T) {
	now := time.Now().UTC()
	sandboxCall := "call-1"
	subagentThread := "thread-1"

	for _, tc := range []struct {
		name       string
		row        harnessToolRow
		userCancel bool
		want       string
	}{
		{
			name:       "pending approval on user cancel is aborted before dispatch",
			row:        harnessToolRow{DispatchState: HarnessToolDispatchPendingApproval},
			userCancel: true,
			want:       harness.ToolAbortedBeforeDispatchText,
		},
		{
			name:       "queued without dispatch on user cancel is aborted before dispatch",
			row:        harnessToolRow{DispatchState: HarnessToolDispatchQueued},
			userCancel: true,
			want:       harness.ToolAbortedBeforeDispatchText,
		},
		{
			name:       "waiting sandbox without dispatch on user cancel is aborted before dispatch",
			row:        harnessToolRow{DispatchState: HarnessToolDispatchWaitingSandbox},
			userCancel: true,
			want:       harness.ToolAbortedBeforeDispatchText,
		},
		{
			name:       "queued without dispatch on non-cancel recovery is not started",
			row:        harnessToolRow{DispatchState: HarnessToolDispatchQueued},
			userCancel: false,
			want:       harness.ToolNotStartedText,
		},
		{
			name:       "dispatched state is outcome unknown",
			row:        harnessToolRow{DispatchState: HarnessToolDispatchDispatched},
			userCancel: true,
			want:       harness.ToolOutcomeUnknownText,
		},
		{
			name:       "dispatched timestamp is outcome unknown",
			row:        harnessToolRow{DispatchedAt: &now},
			userCancel: true,
			want:       harness.ToolOutcomeUnknownText,
		},
		{
			name:       "sandbox call uuid is outcome unknown",
			row:        harnessToolRow{SandboxCallUUID: &sandboxCall},
			userCancel: false,
			want:       harness.ToolOutcomeUnknownText,
		},
		{
			name:       "subagent thread uuid is outcome unknown",
			row:        harnessToolRow{SubagentThreadUUID: &subagentThread},
			userCancel: true,
			want:       harness.ToolOutcomeUnknownText,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := harnessInterruptedToolHistoryText(tc.row, tc.userCancel); got != tc.want {
				t.Fatalf("harnessInterruptedToolHistoryText() = %q, want %q", got, tc.want)
			}
		})
	}
}
