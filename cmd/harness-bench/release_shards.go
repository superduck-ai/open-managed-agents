package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type shardSummary struct {
	Index           int    `json:"index"`
	RunID           string `json:"run_id"`
	Status          string `json:"status"`
	Planned         int    `json:"planned"`
	Passed          int    `json:"passed"`
	Hits            int    `json:"hits"`
	RemainingTasks  int    `json:"remaining_tasks"`
	RemainingFaults int    `json:"remaining_faults"`
	CleanupOK       bool   `json:"cleanup_ok"`
	DurationMS      int64  `json:"duration_ms"`
	Error           string `json:"error,omitempty"`
	ResourceSamples int    `json:"resource_samples,omitempty"`
	StartRSSKiB     int64  `json:"start_rss_kib,omitempty"`
	EndRSSKiB       int64  `json:"end_rss_kib,omitempty"`
	StartPGConns    int    `json:"start_pg_conns,omitempty"`
	EndPGConns      int    `json:"end_pg_conns,omitempty"`
	FinalQueueBytes uint64 `json:"final_queue_bytes,omitempty"`
}

type shardOutcome struct {
	ID                    string  `json:"ID"`
	Fault                 string  `json:"Fault"`
	Failure               string  `json:"Failure"`
	FirstClaimRedelivered int     `json:"FirstClaimRedelivered"`
	Hit                   bool    `json:"Hit"`
	DurationMS            int64   `json:"DurationMS"`
	RecoveryMS            int64   `json:"RecoveryMS"`
	Phases                *phases `json:"phases,omitempty"`
}

func (s shardOutcome) toOutcome() outcome {
	return outcome{
		ID:                    s.ID,
		Fault:                 s.Fault,
		Failure:               s.Failure,
		FirstClaimRedelivered: s.FirstClaimRedelivered,
		Hit:                   s.Hit,
		DurationMS:            s.DurationMS,
		RecoveryMS:            s.RecoveryMS,
		Phases:                s.Phases,
	}
}

type shardReportFile struct {
	Status     string          `json:"status"`
	Planned    int             `json:"planned"`
	Passed     int             `json:"passed"`
	Hits       int             `json:"hits"`
	CleanupOK  bool            `json:"cleanup_ok"`
	Error      string          `json:"error"`
	DurationMS int64           `json:"duration_ms"`
	Results    []shardOutcome  `json:"results"`
	KVCache    *kvCacheSummary `json:"kv_cache"`
}

type shardRunOutcome struct {
	summary shardSummary
	results []outcome
	kv      *kvCacheSummary
	err     error
}

func (s *suite) checkShards(command, scenario string) error {
	if s.Shards < 1 || s.Shards > 32 {
		return errors.New("shards must be between 1 and 32")
	}
	if s.Shards > 1 && (command != "run" || s.Profile != "release" || scenario != "") {
		return errors.New("shards requires run --profile release without --case")
	}
	if s.ShardIndex != -1 && (s.Shards == 1 || s.ShardIndex < 0 || s.ShardIndex >= s.Shards) {
		return errors.New("shard-index must be within 0..shards-1")
	}
	if s.PrebuiltDir != "" {
		abs, err := filepath.Abs(s.PrebuiltDir)
		if err != nil {
			return err
		}
		s.PrebuiltDir = abs
	}
	return nil
}

func shardForIndex(index, shards int) int {
	if shards <= 1 {
		return 0
	}
	pair := index / 2
	return (pair + pair/shards) % shards
}

func shardTasks(tasks []plan, shardIndex, shards int) []plan {
	if shards <= 1 || shardIndex < 0 {
		return tasks
	}
	out := make([]plan, 0, len(tasks)/shards+shards)
	for i, p := range tasks {
		if shardForIndex(i, shards) == shardIndex {
			out = append(out, p)
		}
	}
	return out
}

func writeReleaseManifest(ctx context.Context, s *stack, plans *suite) error {
	dir := filepath.Dir(s.dir)
	sha, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return err
	}
	evidence, err := baseManifest(ctx, s.dir, plans)
	if err != nil {
		return err
	}
	evidence["commit"] = strings.TrimSpace(string(sha))
	evidence["shards"] = plans.Shards
	evidence["concurrency_per_shard"] = 100
	if err = writeJSON(filepath.Join(dir, "manifest.json"), evidence); err != nil {
		return err
	}
	f, err := os.Create(filepath.Join(dir, "tasks.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	for _, p := range plans.Tasks {
		if err = json.NewEncoder(f).Encode(p); err != nil {
			return err
		}
	}
	return f.Sync()
}

func countShardFaults(tasks []plan) int {
	n := 0
	for _, p := range tasks {
		if p.Fault != "baseline" {
			n++
		}
	}
	return n
}

type shardResourceRow struct {
	Data struct {
		WorkerRSSKiB  int64  `json:"WorkerRSSKiB"`
		PGConnections int    `json:"PGConnections"`
		QueueBytes    uint64 `json:"QueueBytes"`
	} `json:"Data"`
}

func readShardResources(runDir string, summary *shardSummary) {
	f, err := os.Open(filepath.Join(runDir, "resources.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	var items []shardResourceRow
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var row shardResourceRow
		if json.Unmarshal(scan.Bytes(), &row) == nil {
			items = append(items, row)
		}
	}
	summary.ResourceSamples = len(items)
	if len(items) == 0 {
		return
	}
	summary.StartRSSKiB = items[0].Data.WorkerRSSKiB
	summary.StartPGConns = items[0].Data.PGConnections
	last := items[len(items)-1].Data
	summary.EndRSSKiB = last.WorkerRSSKiB
	summary.EndPGConns = last.PGConnections
	summary.FinalQueueBytes = last.QueueBytes
}

func runSingleShard(ctx context.Context, exe, parentDir, prebuiltDir string, plans *suite, shardIndex int) shardRunOutcome {
	shardPlans := shardTasks(plans.Tasks, shardIndex, plans.Shards)
	expectedTasks := len(shardPlans)
	expectedFaults := countShardFaults(shardPlans)
	out := shardRunOutcome{
		summary: shardSummary{
			Index:           shardIndex,
			Status:          "failed",
			Planned:         expectedTasks,
			RemainingTasks:  expectedTasks,
			RemainingFaults: expectedFaults,
		},
	}
	args := []string{
		"run",
		"--profile", "release",
		"--seed", strconv.FormatUint(plans.Seed, 10),
		"--timing", "prod-timing",
		"--shards", strconv.Itoa(plans.Shards),
		"--shard-index", strconv.Itoa(shardIndex),
		"--prebuilt-dir", prebuiltDir,
	}
	logFile, err := os.Create(filepath.Join(parentDir, fmt.Sprintf("shard-%d.log", shardIndex)))
	if err != nil {
		out.summary.Error = err.Error()
		out.err = err
		return out
	}
	defer logFile.Close()

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 45 * time.Second
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	var runDir string
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		defer pr.Close()
		scan := bufio.NewScanner(pr)
		for scan.Scan() {
			line := scan.Text()
			_, _ = fmt.Fprintln(logFile, line)
			if runDir == "" {
				trimmed := strings.TrimSpace(line)
				if trimmed != "" {
					runDir = trimmed
				}
			}
		}
	}()

	runErr := cmd.Run()
	_ = pw.Close()
	<-scanDone

	if runDir == "" {
		if runErr == nil {
			runErr = errors.New("missing shard output directory")
		}
		out.summary.Error = runErr.Error()
		out.err = fmt.Errorf("shard %d: %w", shardIndex, runErr)
		return out
	}
	out.summary.RunID = filepath.Base(runDir)
	readShardResources(runDir, &out.summary)

	raw, readErr := os.ReadFile(filepath.Join(runDir, "report.json"))
	if readErr != nil {
		joined := errors.Join(runErr, readErr)
		out.summary.Error = joined.Error()
		out.err = fmt.Errorf("shard %d (%s): %w", shardIndex, out.summary.RunID, joined)
		return out
	}
	var rep shardReportFile
	if unmarshalErr := json.Unmarshal(raw, &rep); unmarshalErr != nil {
		joined := errors.Join(runErr, unmarshalErr)
		out.summary.Error = joined.Error()
		out.err = fmt.Errorf("shard %d (%s): %w", shardIndex, out.summary.RunID, joined)
		return out
	}

	confirmedHits := 0
	out.results = make([]outcome, len(rep.Results))
	for idx, r := range rep.Results {
		out.results[idx] = r.toOutcome()
		if r.Hit && r.Failure == "" {
			confirmedHits++
		}
	}
	out.kv = rep.KVCache
	out.summary.Status = rep.Status
	out.summary.Passed = rep.Passed
	out.summary.Hits = confirmedHits
	out.summary.RemainingTasks = max(0, expectedTasks-rep.Passed)
	out.summary.RemainingFaults = max(0, expectedFaults-confirmedHits)
	out.summary.CleanupOK = rep.CleanupOK
	out.summary.DurationMS = rep.DurationMS
	out.summary.Error = rep.Error

	if runErr != nil || rep.Status != "passed" || !rep.CleanupOK || out.summary.RemainingTasks > 0 || out.summary.RemainingFaults > 0 {
		if runErr == nil && rep.Error != "" {
			runErr = errors.New(rep.Error)
		} else if runErr == nil {
			runErr = fmt.Errorf("status=%s cleanup_ok=%t remaining_tasks=%d remaining_faults=%d", rep.Status, rep.CleanupOK, out.summary.RemainingTasks, out.summary.RemainingFaults)
		}
		out.err = fmt.Errorf("shard %d (%s): %w", shardIndex, out.summary.RunID, runErr)
	}
	return out
}

func waitShardStagger(ctx context.Context, shardIndex int) error {
	if shardIndex <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(shardIndex) * 2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func runShardedRelease(ctx context.Context, s *stack, plans *suite) error {
	s.applySuite(plans)
	if err := s.build(ctx); err != nil {
		return err
	}
	if err := writeReleaseManifest(ctx, s, plans); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	parentDir := filepath.Dir(s.dir)
	outcomes := make([]shardRunOutcome, plans.Shards)
	var wg sync.WaitGroup
	for i := 0; i < plans.Shards; i++ {
		wg.Go(func() {
			if err := waitShardStagger(ctx, i); err != nil {
				shardPlans := shardTasks(plans.Tasks, i, plans.Shards)
				outcomes[i] = shardRunOutcome{
					summary: shardSummary{
						Index:           i,
						Status:          "failed",
						Planned:         len(shardPlans),
						RemainingTasks:  len(shardPlans),
						RemainingFaults: countShardFaults(shardPlans),
						Error:           err.Error(),
					},
					err: fmt.Errorf("shard %d: %w", i, err),
				}
				return
			}
			outcomes[i] = runSingleShard(ctx, exe, parentDir, s.dir, plans, i)
			sm := outcomes[i].summary
			fmt.Printf("shard %d (%s): status=%s passed=%d/%d hits=%d cleanup_ok=%t elapsed=%dms\n", sm.Index, sm.RunID, sm.Status, sm.Passed, sm.Planned, sm.Hits, sm.CleanupOK, sm.DurationMS)
		})
	}
	wg.Wait()

	plans.ShardRuns = make([]shardSummary, plans.Shards)
	byID := make(map[string]outcome, len(plans.Tasks))
	kvs := make([]*kvCacheSummary, 0, plans.Shards)
	var errs []error
	for i, o := range outcomes {
		plans.ShardRuns[i] = o.summary
		if o.kv != nil {
			kvs = append(kvs, o.kv)
		}
		for _, r := range o.results {
			byID[r.ID] = r
		}
		if o.err != nil {
			errs = append(errs, o.err)
		}
	}
	plans.Results = make([]outcome, 0, len(plans.Tasks))
	for _, p := range plans.Tasks {
		if r, ok := byID[p.ID]; ok {
			plans.Results = append(plans.Results, r)
		}
	}
	plans.KVCache = mergeKVCache(kvs)
	if len(errs) == 0 && len(plans.Tasks) > 0 {
		now := time.Now()
		plans.ConvergedAt = &now
	}
	return errors.Join(errs...)
}

func (s *suite) releaseShardsReport() string {
	if len(s.ShardRuns) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nSharded isolated execution (%d isolated stacks, concurrency 100 per shard):\n\n", len(s.ShardRuns))
	b.WriteString("| Shard | Run ID | Status | Passed / Planned | Confirmed Faults | Remaining Tasks / Faults | Cleanup | Elapsed (ms) | Worker RSS KiB (Start -> End) | PG Conns (Start -> End) |\n")
	b.WriteString("| ---: | --- | --- | ---: | ---: | ---: | --- | ---: | --- | --- |\n")
	for _, sh := range s.ShardRuns {
		fmt.Fprintf(&b, "| %d | %s | %s | %d / %d | %d | %d / %d | %t | %d | %d -> %d | %d -> %d |\n",
			sh.Index, sh.RunID, sh.Status, sh.Passed, sh.Planned, sh.Hits, sh.RemainingTasks, sh.RemainingFaults, sh.CleanupOK, sh.DurationMS, sh.StartRSSKiB, sh.EndRSSKiB, sh.StartPGConns, sh.EndPGConns)
	}
	return b.String()
}
