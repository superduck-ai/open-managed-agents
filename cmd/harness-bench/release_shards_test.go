package main

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestParseReleaseShards(t *testing.T) {
	s, err := parse([]string{"run", "--profile", "release", "--shards", "10", "--seed", "42"})
	if err != nil {
		t.Fatalf("parse sharded release: %v", err)
	}
	if s.Shards != 10 || s.ShardIndex != -1 || len(s.Tasks) != 10000 {
		t.Fatalf("unexpected suite: shards=%d shardIndex=%d tasks=%d", s.Shards, s.ShardIndex, len(s.Tasks))
	}

	sub, err := parse([]string{"run", "--profile", "release", "--shards", "10", "--shard-index", "3", "--prebuilt-dir", t.TempDir()})
	if err != nil {
		t.Fatalf("parse shard worker: %v", err)
	}
	if len(sub.Tasks) != 1000 || !filepath.IsAbs(sub.PrebuiltDir) {
		t.Fatalf("unexpected sub suite: tasks=%d prebuilt=%q", len(sub.Tasks), sub.PrebuiltDir)
	}

	for _, args := range [][]string{
		{"run", "--profile", "standard", "--shards", "2"},
		{"run", "--profile", "release", "--shards", "0"},
		{"run", "--profile", "release", "--shards", "33"},
		{"run", "--profile", "release", "--shard-index", "0"},
		{"run", "--profile", "release", "--shards", "4", "--shard-index", "4"},
		{"doctor", "--shards", "2"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestShardTasksBijection(t *testing.T) {
	full, err := parse([]string{"run", "--profile", "release", "--seed", "42"})
	if err != nil {
		t.Fatalf("parse full release: %v", err)
	}
	const shards = 10
	seen := make(map[string]plan, len(full.Tasks))
	totalFaults := 0

	for shardIndex := 0; shardIndex < shards; shardIndex++ {
		part := shardTasks(full.Tasks, shardIndex, shards)
		if len(part) != 1000 {
			t.Fatalf("shard %d tasks = %d, want 1000", shardIndex, len(part))
		}
		faultCount := 0
		turnCounts := map[int]int{}
		windowCounts := map[string]int{}
		for _, p := range part {
			if _, dup := seen[p.ID]; dup {
				t.Fatalf("duplicate task %s across shards", p.ID)
			}
			seen[p.ID] = p
			if p.Fault != "baseline" {
				faultCount++
				turnCounts[p.Turns]++
				windowCounts[p.Fault]++
			}
		}
		if faultCount != 30 {
			t.Fatalf("shard %d faults = %d, want 30", shardIndex, faultCount)
		}
		totalFaults += faultCount
		if turnCounts[1] != 15 || turnCounts[3] != 15 {
			t.Fatalf("shard %d turn distribution = %+v, want 15/15", shardIndex, turnCounts)
		}
		for _, w := range faults {
			if windowCounts[w] < 2 {
				t.Fatalf("shard %d window %s count = %d, want >= 2", shardIndex, w, windowCounts[w])
			}
		}
	}

	if len(seen) != len(full.Tasks) || totalFaults != 300 {
		t.Fatalf("union mismatch: seen=%d totalFaults=%d", len(seen), totalFaults)
	}
	for _, p := range full.Tasks {
		got, ok := seen[p.ID]
		if !ok || got.Fault != p.Fault || got.Turns != p.Turns {
			t.Fatalf("missing or altered task %+v: got %+v ok=%t", p, got, ok)
		}
	}
}

func TestMergeKVCache(t *testing.T) {
	if got := mergeKVCache([]*kvCacheSummary{nil, {}}); got != nil {
		t.Fatalf("expected nil for empty summaries, got %+v", got)
	}
	a := &kvCacheSummary{
		TotalRequests:             100,
		ColdRequests:              40,
		WarmRequests:              60,
		PrefixHits:                59,
		PrefixMisses:              1,
		MaxBreakpoints:            2,
		BreakpointLimitViolations: 0,
		MissReasons:               map[string]int{"system_changed": 1},
	}
	b := &kvCacheSummary{
		TotalRequests:             50,
		ColdRequests:              10,
		WarmRequests:              40,
		PrefixHits:                40,
		PrefixMisses:              0,
		MaxBreakpoints:            3,
		BreakpointLimitViolations: 1,
	}
	got := mergeKVCache([]*kvCacheSummary{a, nil, b})
	if got == nil {
		t.Fatal("expected merged summary")
	}
	if got.TotalRequests != 150 || got.ColdRequests != 50 || got.WarmRequests != 100 || got.PrefixHits != 99 || got.PrefixMisses != 1 {
		t.Fatalf("unexpected merged counts: %+v", got)
	}
	if got.MaxBreakpoints != 3 || got.BreakpointLimitViolations != 1 || got.MissReasons["system_changed"] != 1 {
		t.Fatalf("unexpected merged metadata: %+v", got)
	}
	if math.Abs(got.WarmPrefixHitRate-0.99) > 1e-9 {
		t.Fatalf("WarmPrefixHitRate = %v, want 0.99", got.WarmPrefixHitRate)
	}
}

func TestInstallPrebuiltBinaries(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	for _, bin := range []string{"oma-server", "oma-harness-worker", "oma-tool-worker"} {
		if err := os.WriteFile(filepath.Join(src, bin), []byte("binary-"+bin), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := installPrebuiltBinaries(src, dst); err != nil {
		t.Fatalf("installPrebuiltBinaries: %v", err)
	}
	for _, bin := range []string{"oma-server", "oma-harness-worker", "oma-tool-worker"} {
		data, err := os.ReadFile(filepath.Join(dst, bin))
		if err != nil || string(data) != "binary-"+bin {
			t.Fatalf("unexpected content for %s: %q err=%v", bin, string(data), err)
		}
	}
}
