package db

import "testing"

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
