package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestScanStrategiesRequireRollingTraffic(t *testing.T) {
	for _, strategy := range []string{"coalesce", "api-only"} {
		t.Run(strategy, func(t *testing.T) {
			for _, args := range [][]string{{"--case", "rolling"}, {"--profile", "rolling"}, {"--profile", "smoke"}} {
				if _, err := parse(append([]string{"run", "--strategy", strategy}, args...)); err == nil {
					t.Fatal(args)
				}
			}
			if _, err := parse([]string{"run", "--profile", "rolling", "--rps", "50", "--strategy", strategy}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCapacityCountsOnlyWindowStarts(t *testing.T) {
	from := time.Now()
	until := from.Add(time.Second)
	rows := []arrival{{Start: from, End: until, Publications: publicationStats([]probe.Event{
		{Point: "F01", PID: 1}, {Point: "F02", PID: 1}, {Point: "F01", PID: 2, WorkerPublish: true}, {Point: "F01", PID: 2, WorkerPublish: true}, {Point: "claim", PID: 2},
	})}, {Start: until, Publications: publications{Attempts: 7}}, {Due: from, Missed: true}}
	w := windowStats("rolling", from, until, rows, []queuePoint{{At: from, Messages: 8}, {At: from.Add(time.Second / 2), Messages: 2}, {At: until, Messages: 22}})
	if w.Publications.Attempts != 3 || w.Publications.Sent != 1 || w.Publications.WorkerAttempts != 2 || w.Publications.CrossPID != 1 || w.Publications.MixedWorker != 1 || w.Publications.Repeated != 1 || w.Publications.SamePID != 1 || w.MeanMessages != 5 {
		t.Fatal(w)
	}
}

func TestPublicationOrigins(t *testing.T) {
	for _, tc := range []struct {
		pid, cross, mixed int
		worker            bool
	}{{1, 0, 0, true}, {2, 1, 0, true}, {2, 1, 1, false}} {
		p := publicationStats([]probe.Event{{Point: "F01", PID: 1, WorkerPublish: true}, {Point: "F01", PID: tc.pid, WorkerPublish: tc.worker}})
		if p.CrossPID != tc.cross || p.MixedWorker != tc.mixed {
			t.Fatal(tc, p)
		}
	}
}

func TestScanEvidenceByWindow(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().UTC()
	middle := start.Add(time.Second)
	end := middle.Add(time.Second)
	r := trafficReport{Windows: []trafficWindow{{From: start, Until: middle}, {From: middle, Until: end}}}
	if err := r.readScans(dir); err == nil {
		t.Fatal("accepted missing scans")
	}
	f, err := os.Create(filepath.Join(dir, "scans.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []probe.Scan{{At: start, Concurrent: 3, DurationUS: 12222}, {At: middle, Concurrent: 2, DurationUS: 5987}, {At: end, Concurrent: 9, DurationUS: 99999}} {
		if err := json.NewEncoder(f).Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r.readScans(dir); err != nil {
		t.Fatal(err)
	}
	a, b := r.Windows[0].Scans, r.Windows[1].Scans
	if a.Peak != 3 || a.Duration.Count != 1 || a.Duration.P95MS != 12 || b.Peak != 2 || b.Duration.Count != 1 || b.Duration.P95MS != 5 {
		t.Fatal(a, b)
	}
}
