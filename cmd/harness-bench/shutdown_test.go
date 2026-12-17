package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestShutdownTraceFiltersStages(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	exit := start.Add(5 * time.Second)
	claim := start.Add(30 * time.Millisecond)
	read := func() (*shutdownTrace, error) { return readShutdown(dir, 1, 2, start, exit, claim) }
	write := func(pid int, events ...probe.Stage) {
		t.Helper()
		f, err := os.Create(probe.StagePath(dir, pid))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, e := range events {
			if err := json.NewEncoder(f).Encode(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := read(); err == nil {
		t.Fatal("accepted missing files")
	}
	var owner []probe.Stage
	for _, name := range []string{"draining", "unsubscribed", "pollers_wait", "pollers_done", "deliveries_done", "serve_done", "connection_closing", "connection_closed", "database_closed"} {
		owner = append(owner, probe.Stage{At: start.Add(time.Millisecond), Name: name})
	}
	write(1, owner...)
	wrong := probe.Stage{At: start, Name: "other"}
	late := probe.Stage{At: exit, Name: "consumers_started"}
	write(2, wrong, late)
	if _, err := read(); err == nil {
		t.Fatal("accepted unrelated poller starts")
	}
	right := probe.Stage{At: start.Add(2 * time.Millisecond), Name: "consumers_started"}
	stale := probe.Stage{At: start.Add(-time.Second), Name: "consumers_started"}
	write(1, append(owner, stale)...)
	same, err := readShutdown(dir, 1, 1, start, exit, start.Add(-time.Millisecond))
	if err != nil || !same.Stages["consumers_started"].Equal(stale.At) {
		t.Fatal(same, err)
	}
	write(2, right, stale, wrong, late)
	tr, err := read()
	if err != nil || !tr.Stages["consumers_started"].Equal(right.At) {
		t.Fatal(tr, err)
	}
}

func TestShutdownOrder(t *testing.T) {
	tr := shutdownTrace{Stages: map[string]time.Time{}}
	start := time.Now()
	for i, key := range []string{"draining", "unsubscribed", "pollers_wait", "pollers_done", "deliveries_done", "serve_done", "exit"} {
		tr.Stages[key] = start.Add(time.Duration(i) * time.Millisecond)
	}
	if !tr.ordered() {
		t.Fatal(tr)
	}
	tr.Stages["unsubscribed"] = start.Add(time.Second)
	if tr.ordered() {
		t.Fatal(tr)
	}
}

func TestReleaseTimeoutOnlyTargetsGraceful(t *testing.T) {
	for _, name := range []string{"rolling", "claim-cancel", "baseline", "graceful,rolling"} {
		if _, err := parse([]string{"run", "--case", name, "--strategy", "release-timeout"}); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
	if _, err := parse([]string{"run", "--case", "graceful", "--strategy", "release-timeout"}); err != nil {
		t.Fatal(err)
	}
}
