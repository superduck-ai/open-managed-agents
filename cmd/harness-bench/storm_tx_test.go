package main

import (
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestFinishTransactions(t *testing.T) {
	tx := pooltrace.Transaction{Calls: []pooltrace.Call{
		{Stage: "begin", Method: "BEGIN", DurationNS: 1},
		{Stage: "events", Method: "Mapper.Save", OffsetNS: 2, DurationNS: 3},
		{Stage: "events", Method: "Mapper.Save", OffsetNS: 5, DurationNS: 3},
		{Stage: "commit", Method: "COMMIT", OffsetNS: 8, DurationNS: 1},
	}}
	h := pooltrace.Hold{Tx: &tx, Path: pooltrace.Record, StartNS: 1, DurationNS: 10}
	for _, change := range []func(*pooltrace.Call){
		func(c *pooltrace.Call) { c.Failed = true },
		func(c *pooltrace.Call) { c.OffsetNS = 1 },
		func(c *pooltrace.Call) { c.Stage = "commit" },
		func(c *pooltrace.Call) { c.DurationNS = 15 },
	} {
		save := tx.Calls[2]
		change(&tx.Calls[2])
		if err := new(txEvidence).add(h, map[string]*txGroup{}, map[string]*txGroup{}); err == nil {
			t.Fatal("invalid call accepted")
		}
		tx.Calls[2] = save
	}
	if err := new(txEvidence).measure([]pooltrace.Hold{h}, 0, 11, stormSize); err == nil {
		t.Fatal("missing transactions")
	}
	extra := []pooltrace.Call{}
	for _, name := range []string{"session", "lease", "turn", "history", "finish", "settle", "idle"} {
		extra = append(extra, pooltrace.Call{Stage: name, Method: "Mapper.Other", OffsetNS: 8})
	}
	tx.Calls = append(append(tx.Calls[:3:3], extra...), tx.Calls[3])
	holds := make([]pooltrace.Hold, stormSize)
	for i := range holds {
		holds[i] = h
	}
	var e txEvidence
	if err := e.measure(holds, 1, 11, stormSize); err != nil {
		t.Fatal(err)
	}
	if e.P99NS != 10 || e.Stages[0].P95NS != 6 || e.Methods[0].P95NS != 3 || e.Stages[1].Name != "between" || e.Stages[1].TotalNS != stormSize*2 {
		t.Fatal(e)
	}
}

func TestFinishWindowIncludesLateReleases(t *testing.T) {
	var calls []pooltrace.Call
	for _, name := range []string{"begin", "session", "lease", "turn", "events", "history", "finish", "settle", "idle", "commit"} {
		calls = append(calls, pooltrace.Call{Stage: name, Method: "test"})
	}
	holds := make([]pooltrace.Hold, 102)
	for i := range holds {
		holds[i] = pooltrace.Hold{Path: pooltrace.Record, StartNS: int64(i), DurationNS: int64(i + 100), Tx: &pooltrace.Transaction{Calls: calls}}
	}
	var e txEvidence
	if err := e.measure(holds, 1, 101, 100); err != nil || e.Count != 100 || e.P50NS != 150 || e.P95NS != 195 || e.P99NS != 199 || e.MaxNS != 200 {
		t.Fatal(e, err)
	}
}

func TestStormTransactionOverlay(t *testing.T) {
	const path = "internal/db/cloud_harness_turns.go"
	src, err := instrument("../../"+path, false, false)
	if err != nil {
		t.Fatal(err)
	}
	src, err = stormStages(path, src)
	if err != nil || !strings.Contains(src, `"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"`) || !strings.Contains(src, "pooltrace.Statements{") || !strings.Contains(src, `pooltrace.Stage(ctx,"ledger_replay")`) {
		t.Fatal("incomplete transaction overlay", err)
	}
}
