package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestRuntimeBoundary(t *testing.T) {
	d := pooltrace.Sticky{Request: 10, Deadline: 60, End: 65, Outcome: "timeout"}
	for _, x := range []struct {
		queued, start, reply int64
		want                 string
	}{
		{0, 65, 66, "invalid"}, {8, 65, 66, "invalid"}, {70, 65, 66, "invalid"},
		{61, 65, 66, "pre_queue"}, {20, 65, 66, "queued"}, {15, 20, 65, "callback"}, {15, 20, 22, "return"},
	} {
		w := pooltrace.Sticky{Queued: x.queued, Start: x.start, Reply: x.reply, End: x.reply + 1}
		if got := runtimeBoundary(d, w); got != x.want {
			t.Fatalf("%+v got %s", x, got)
		}
	}
}

func TestRuntimeNATSAnchors(t *testing.T) {
	for _, raw := range []string{"", "type Msg struct {", "type Msg struct { if sub.pHead == nil { if sub.pHead == nil {"} {
		if _, err := instrumentNATS(raw); err == nil {
			t.Fatal("accepted missing or ambiguous enqueue hook")
		}
	}
}
