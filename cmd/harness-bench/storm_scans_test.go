package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestStormScanComparison(t *testing.T) {
	for _, args := range [][]string{
		{"--profile", "storm-load", "--strategy", "api-only"},
		{"--profile", "storm", "--strategy", "coalesce"},
		{"--profile", "storm-load", "--rps", "20", "--strategy", "fixed"},
		{"--profile", "crash", "--rps", "20", "--strategy", "coalesce"},
	} {
		if _, err := parse(append([]string{"run"}, args...)); err == nil {
			t.Fatal(args)
		}
	}
	for _, strategy := range []string{"production", "coalesce", "api-only"} {
		s, err := parse([]string{"run", "--profile", "storm-load", "--rps", "20", "--strategy", strategy})
		if err != nil || s.Strategy != strategy {
			t.Fatalf("%s: %v", strategy, err)
		}
	}
}

func TestStormScanTreatment(t *testing.T) {
	w := stormWindow{}
	if w.scanEvidence("api-only") {
		t.Fatal("missing trigger evidence")
	}
	w.Trace = pooltrace.Snapshot{Triggers: 8, OtherAcquires: 20}
	w.Publications.WorkerAttempts = 1
	if w.scanEvidence("api-only") {
		t.Fatal("worker published")
	}
	w.Publications.WorkerAttempts = 0
	if !w.scanEvidence("api-only") || w.scanEvidence("coalesce") {
		t.Fatal("disabled scan evidence")
	}
	w.Trace.Starts, w.Trace.Peak, w.Trace.ScanAcquires = 4, 2, 5
	if w.scanEvidence("coalesce") || w.scanEvidence("api-only") || !w.scanEvidence("production") {
		t.Fatal("parallel scans")
	}
	w.Trace.Peak = 1
	if !w.scanEvidence("coalesce") {
		t.Fatal("serialized scans")
	}
}

func TestStormPoolOverlay(t *testing.T) {
	t.Chdir("../..")
	if err := addPoolOverlay(t.TempDir(), map[string]string{}); err != nil {
		t.Fatal(err)
	}
}
