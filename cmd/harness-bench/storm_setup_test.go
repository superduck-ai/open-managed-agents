package main

import (
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestSetupTiming(t *testing.T) {
	var row stageRow
	start, end := time.UnixMicro(0), time.UnixMicro(100)
	data := &pooltrace.Setup{}
	if row.measureSetup(nil, start, end) == nil || row.measureSetup(data, start, end) == nil {
		t.Fatal("accepted missing marks")
	}
	for i, name := range setupNames[:len(setupNames)-1] {
		data.Points = append(data.Points, pooltrace.SetupPoint{Name: name, AtUS: int64(i + 1)})
	}
	save := data.Points[1]
	for _, p := range []pooltrace.SetupPoint{{Name: save.Name, AtUS: 0}, {Name: save.Name, AtUS: 101}, {Name: "other", AtUS: 2}} {
		data.Points[1] = p
		if row.measureSetup(data, start, end) == nil {
			t.Fatal("accepted invalid point", p)
		}
	}
	data.Points[1] = save
	data.Database = []pooltrace.SetupDB{{Operation: "catalog", WaitNS: 1200, HoldNS: 2100}, {Operation: "catalog", WaitNS: 900, HoldNS: 900}}
	if err := row.measureSetup(data, start, end); err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, name := range setupNames {
		total += row.SetupUS[name]
	}
	if total != 100 || row.SetupUS["db_wait"] != 2 || row.SetupUS["db_hold"] != 3 {
		t.Fatal(row.SetupUS)
	}
}
