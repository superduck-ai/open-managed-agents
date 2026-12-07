package sessions

import (
	"testing"
	"time"
)

func TestStreamReplaySuppressesOverlappingLiveEvents(t *testing.T) {
	thread := "thread"
	connection := newStreamConnection(thread, true, nil)
	event := sessionStreamEvent{ExternalID: "replayed", EventType: "span.model_request_start", ThreadExternalID: &thread}
	connection.rememberReplay("cursor", []sessionStreamEvent{event})
	for _, id := range []string{"cursor", "replayed", "replayed"} {
		event.ExternalID = id
		if _, accepted := connection.event(sessionEventDelivery{event: event}); accepted {
			t.Fatalf("replayed event %s delivered again", id)
		}
	}
	event.ExternalID = "live"
	if _, accepted := connection.event(sessionEventDelivery{event: event}); !accepted {
		t.Fatal("new live event rejected")
	}
	connection = newStreamConnection(thread, true, nil)
	connection.rememberReplay("", nil)
	if !connection.accepts(event) {
		t.Fatal("connection without cursor changed")
	}
}

func TestObserveDeliveredHoldsCursorWhilePendingInputUnprocessed(t *testing.T) {
	sub := &EventSubscription{
		connection: newStreamConnection("primary", true, nil),
		pendingIDs: make(map[string]struct{}),
	}
	first := sessionStreamEvent{ExternalID: "sevt_1", EventType: "session.status_running", PrimaryThread: true, ProcessedAt: time.Now()}
	if !sub.connection.accepts(first) {
		t.Fatal("first event rejected")
	}
	sub.observeDelivered(first)
	if sub.lastCursorID != "sevt_1" {
		t.Fatalf("lastCursorID = %q, want sevt_1", sub.lastCursorID)
	}

	// Pending user.message (zero ProcessedAt) must NOT advance lastCursorID past sevt_1.
	queued := sessionStreamEvent{ExternalID: "sevt_queued", EventType: "user.message", PrimaryThread: true}
	if !sub.connection.accepts(queued) {
		t.Fatal("queued user.message rejected")
	}
	sub.observeDelivered(queued)
	if sub.lastCursorID != "sevt_1" {
		t.Fatalf("lastCursorID advanced past pending event to %q", sub.lastCursorID)
	}

	// Duplicate finalized sevt_1 from catch-up replay is suppressed, while upgraded sevt_queued is accepted and advances cursor!
	if sub.connection.accepts(first) {
		t.Fatal("duplicate sevt_1 was not suppressed")
	}
	upgraded := queued
	upgraded.ProcessedAt = time.Now()
	if !sub.connection.accepts(upgraded) {
		t.Fatal("processed upgrade of user.message was rejected")
	}
	sub.observeDelivered(upgraded)
	if sub.lastCursorID != "sevt_queued" {
		t.Fatalf("lastCursorID = %q, want sevt_queued", sub.lastCursorID)
	}
}
