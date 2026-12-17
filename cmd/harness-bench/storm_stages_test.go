package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestStormStageTimes(t *testing.T) {
	at := func(n int) time.Time { return time.Unix(100, int64(n)*1000) }
	p := &probe.PollTimes{Capacity: at(4), Fetch: at(5), Received: at(6), Reserved: at(7), ClaimStart: at(8), ClaimEnd: at(9)}
	commit, ack := at(12), at(14)
	events := acceptedEvents{"claim": {{Poll: p}}, "F01": {{At: at(2)}}, "F02": {{At: at(3)}}, "model-commit": {{CommitStart: &commit, At: at(13)}}, "global-ack": {{AckStart: &ack, At: at(15)}}, "provider-in": {{At: at(10)}}}
	measure := func() (stageRow, error) { return stageDurations(20, at(0), at(1), events) }
	if _, err := measure(); err == nil {
		t.Fatal("accepted missing provider timing")
	}
	events["provider-out"] = []probe.Event{{At: at(11)}}
	p.Fetch = at(7)
	if _, err := measure(); err == nil {
		t.Fatal("accepted reversed fetch")
	}
	p.Fetch = at(5)
	row, err := measure()
	if err != nil || row.ElapsedUS != 15 {
		t.Fatalf("timeline %v: %v", row, err)
	}
	for _, name := range stageNames {
		if row.StagesUS[name] != 1 {
			t.Fatal(name)
		}
	}
	events["F02"][0].At = at(10)
	row, err = measure()
	if err != nil || row.StagesUS["publish"] != 4 || row.StagesUS["capacity"] != 0 || row.StagesUS["fetch"] != 0 {
		t.Fatalf("overlap %v %v", row, err)
	}
}

func TestStormTailByRequest(t *testing.T) {
	rows := make([]stageRow, 101)
	rows[3] = stageRow{ElapsedUS: 100, StagesUS: map[string]int64{"fetch": 30, "pg_claim": 70}}
	rows[4] = stageRow{ElapsedUS: 90, StagesUS: map[string]int64{"fetch": 50, "pg_claim": 40}}
	rows[7] = stageRow{ElapsedUS: 80, StagesUS: map[string]int64{"fetch": 80}}
	for _, s := range summarizeStages(rows) {
		if s.Name == "fetch" && (s.TailMeanUS != 40 || s.P99US != 50 || s.MaxUS != 80) {
			t.Fatal(s)
		}
	}
}
