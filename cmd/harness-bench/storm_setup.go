package main

import (
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

const (
	setupTextPath    = "internal/harnessworker/text.go"
	setupRequestPath = "internal/codesessions/model_requests.go"
	setupHistoryPath = "internal/cloudharness/ext/persistence/tiered/reconcile.go"
)

var setupNames = []string{"dispatch", "inputs", "session", "tools", "history", "catalog", "step_state", "request_build", "upstream", "payload", "thread", "pricing_budget", "event_prepare", "start_record", "model_start", "ledger_arm", "transport"}
var setupResources = []string{"db_wait", "db_hold"}

func (r *stageRow) measureSetup(data *pooltrace.Setup, start, end time.Time) error {
	if data == nil || len(data.Points) != len(setupNames)-1 {
		return fmt.Errorf("incomplete model setup timing")
	}
	r.SetupUS = make(map[string]int64, len(setupNames)+2)
	prev := start.UnixMicro()
	for i, p := range data.Points {
		if p.Name != setupNames[i] || p.AtUS < prev || p.AtUS > end.UnixMicro() {
			return fmt.Errorf("invalid setup timing at %s, expected %s", p.Name, setupNames[i])
		}
		r.SetupUS[p.Name] = p.AtUS - prev
		prev = p.AtUS
	}
	r.SetupUS["transport"] = end.UnixMicro() - prev
	r.HistorySource = data.HistorySource
	r.SetupDB = data.Database
	var wait, hold int64
	for _, op := range data.Database {
		if op.WaitNS < 0 || op.HoldNS < 0 {
			return fmt.Errorf("negative setup database timing")
		}
		wait += op.WaitNS
		hold += op.HoldNS
	}
	r.SetupUS["db_wait"] = wait / 1000
	r.SetupUS["db_hold"] = hold / 1000
	return nil
}
