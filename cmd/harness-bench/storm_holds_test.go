package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestHoldContention(t *testing.T) {
	holds := []pooltrace.Hold{
		{Path: pooltrace.Record, StartNS: 5, DurationNS: 15},
		{Path: pooltrace.Webhook, StartNS: 12, DurationNS: 6},
		{Path: pooltrace.Budget, StartNS: 18, AcquireNS: 4, DurationNS: 15},
	}
	if _, err := summarizeHolds(nil, 10, 25, 2); err == nil {
		t.Fatal("accepted missing evidence")
	}
	if _, err := summarizeHolds(holds, 10, 25, 1); err == nil {
		t.Fatal("exceeded capacity")
	}
	s, err := summarizeHolds(holds, 10, 25, 2)
	if err != nil || s.Peak != 2 || s.ContendedNS != 4 {
		t.Fatal(s, err)
	}
	r, w, b := s.Paths[pooltrace.Record], s.Paths[pooltrace.Webhook], s.Paths[pooltrace.Budget]
	if r.OccupiedNS != 10 || r.P95NS != 15 || w.OccupiedNS != 6 || b.OccupiedNS != 7 || r.ContendedNS != 4 || w.ContendedNS != 4 || b.ContendedNS != 0 {
		t.Fatal(s)
	}
}
