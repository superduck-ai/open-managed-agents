package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestStickyDeadlineEvidence(t *testing.T) {
	d := pooltrace.Sticky{Outcome: "timeout", Request: 10, Deadline: 60, End: 65}
	for _, r := range []pooltrace.Sticky{{Start: 9, Reply: 55, End: 56}, {Start: 20, Reply: 19, End: 56}, {Start: 20, Reply: 50, End: 48}} {
		if stickyBoundary(d, r) != "invalid" {
			t.Fatal("accepted impossible timestamps")
		}
	}
	for _, tc := range []struct {
		start, reply, end int64
		want              string
	}{{61, 62, 63, "callback_late"}, {15, 61, 62, "before_reply"}, {15, 45, 65, "respond_crossed"}, {15, 16, 22, "after_respond"}} {
		if got := stickyBoundary(d, pooltrace.Sticky{Start: tc.start, Reply: tc.reply, End: tc.end}); got != tc.want {
			t.Fatal(got)
		}
	}
}

func TestStickyInvalidSamples(t *testing.T) {
	for _, args := range [][]string{{"--sessions", "3"}, {"--rounds", "1"}, {"--strategy", "sticky-stall", "--rounds", "2"}} {
		if _, err := parse(append([]string{"run", "--profile", "locality", "--strategy", "sticky-trace", "--rps", "25", "--sessions", "100", "--rounds", "12"}, args...)); err == nil {
			t.Fatal(args)
		}
	}
	for _, kind := range []string{"claim", "dispatch", "worker"} {
		var trace stickyTrace
		span := pooltrace.Sticky{Start: 1, Kind: kind, Outcome: "won"}
		if trace.add(span) != nil || trace.add(span) == nil {
			t.Fatal(kind)
		}
	}
	var trace stickyTrace
	if trace.add(pooltrace.Sticky{Kind: "unknown"}) == nil {
		t.Fatal("accepted unknown stage")
	}
}

func TestStickyStrategies(t *testing.T) {
	for _, mode := range []string{"sticky-trace", "sticky-pg", "sticky-ack", "sticky-stall"} {
		if _, err := parse([]string{"run", "--profile", "locality", "--strategy", mode, "--rps", "25", "--sessions", "100", "--rounds", "12"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStickyPredecessor(t *testing.T) {
	previous := pooltrace.Sticky{Start: 10, End: 100, Injected: true, PID: 1}
	next := &stickyTrace{Dispatch: pooltrace.Sticky{Deadline: 60, Outcome: "timeout"}, Worker: pooltrace.Sticky{Start: 110, PID: 1}}
	for _, bad := range []pooltrace.Sticky{{Start: 10, End: 100, Injected: true, PID: 2}, {Start: 10, End: 50, Injected: true, PID: 1}, {Start: 10, End: 100, PID: 1}} {
		if new(stickyReport).countPredecessors(map[string]*stickyTrace{"a": {Worker: bad}, "b": next}) != 0 {
			t.Fatal("unrelated delay")
		}
	}
	if new(stickyReport).countPredecessors(map[string]*stickyTrace{"a": {Worker: previous}, "b": next}) != 1 {
		t.Fatal("missing delayed predecessor")
	}
}
