package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestWorkSamples(t *testing.T) {
	var s workSamples
	s.add(pooltrace.Hold{Path: pooltrace.Record})
	if len(s.summarize().Operations) != 0 {
		t.Fatal("record included")
	}
	s.add(pooltrace.Hold{Path: pooltrace.Work})
	for _, v := range []int64{500, 0, 100} {
		s.add(pooltrace.Hold{Path: pooltrace.Renew, StartNS: int64(time.Millisecond)*v + 100, AcquireNS: 100, DurationNS: 12})
	}
	got := s.summarize()
	if got.RenewPeak500MS != 2 || len(got.Operations) != 2 || got.Operations[1].Name != "unknown" {
		t.Fatal(got)
	}
	if got.Operations[0] != (workMetric{Name: "renew", Count: 3, WaitNS: 300, WaitP99NS: 100, HoldNS: 36, HoldP99NS: 12}) {
		t.Fatal(got)
	}
}

func TestWorkTokenMethods(t *testing.T) {
	var s workSamples
	tx := &pooltrace.Transaction{Calls: []pooltrace.Call{{Stage: "commit", Method: "COMMIT", DurationNS: 7}}}
	s.add(pooltrace.Hold{Path: pooltrace.Record, Tx: tx})
	s.add(pooltrace.Hold{Path: pooltrace.ReplayWait, DurationNS: 2, AcquireNS: 4})
	s.add(pooltrace.Hold{Path: pooltrace.Work, Operation: "(*DB).tokenTransaction", Tx: tx})
	got := s.summarize()
	if len(got.Operations) != 2 || got.Operations[1].Name != "replay_wait" || got.Operations[1].WaitNS != 4 ||
		len(got.TokenMethods) != 1 || got.TokenMethods[0].Name != "commit/COMMIT" || got.TokenMethods[0].TotalNS != 7 {
		t.Fatal(got)
	}
}
