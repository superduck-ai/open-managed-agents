package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSSEFrames(t *testing.T) {
	input := func(id, kind string) string {
		return "id: " + id + "\nevent: " + kind + "\ndata: " + `{"type":"user.message","id":"x"}` + "\n\n"
	}
	for _, bad := range []string{input("", "user.message"), input("z", "user.message"), input("x", "agent.message"), "id: a\nevent: event_delta\ndata: {\"id\":\"a\",\"type\":\"event_delta\"}\n\n"} {
		if err := scanSSE(strings.NewReader(bad), func(event) error { return nil }); err == nil || errors.Is(err, io.EOF) {
			t.Fatal("invalid SSE accepted")
		}
	}
	f := sseFeed{pending: map[string]bool{}, seen: map[string]bool{"cursor": true}}
	if f.record(event{ID: "cursor"}) == nil {
		t.Fatal("replayed cursor accepted")
	}
	if err := scanSSE(strings.NewReader(": connected\n\n"+input("x", "user.message")), f.record); !errors.Is(err, io.EOF) || len(f.events) != 0 || !f.pending["x"] {
		t.Fatal(err)
	}
	e := event{Type: "user.message", ID: "x"}
	if f.record(e) == nil {
		t.Fatal("duplicate pending accepted")
	}
	processed := "now"
	e.Processed = &processed
	if f.record(e) != nil || len(f.events) != 1 || len(f.pending) != 0 || f.record(e) == nil {
		t.Fatal("unexpected processed input handling")
	}
}

func TestSSERecovery(t *testing.T) {
	s, err := parse([]string{"run", "--profile", sseProfile, "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != compactCommit || s.validate() == nil {
		t.Fatal(err)
	}
	p := sseEvidence{FromPID: 1, ToPID: 2, Cursor: "c", ClientCursor: "a", Live: 20, Before: 5, Replay: 6, After: 9, ClientReplay: 4, ClientAfter: 15, Disconnected: true}
	for _, change := range []func(*sseEvidence){
		func(q *sseEvidence) { q.FromPID = q.ToPID },
		func(q *sseEvidence) { q.Disconnected = false },
		func(q *sseEvidence) { q.ClientCursor = q.Cursor },
		func(q *sseEvidence) { q.Replay-- },
		func(q *sseEvidence) { q.ClientReplay++ },
		func(q *sseEvidence) { q.After-- },
		func(q *sseEvidence) { q.ClientAfter++ },
	} {
		q := p
		change(&q)
		if q.valid() {
			t.Fatal(q)
		}
	}
	a, b := event{ID: "a"}, event{ID: "b"}
	if matchSSE([]event{a, b}, []event{b, a}) == nil || matchSSE([]event{a}, []event{a, b}) == nil || !p.valid() {
		t.Fatal(p)
	}
}
