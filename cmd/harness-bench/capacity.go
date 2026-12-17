package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func (s *suite) fixedStrategy() bool {
	return s.quorum() || s.streamFull() || s.pgFailover() || s.combined() || s.directSettlement() || s.Strategy == "production" || s.Profile == stormProfile && quotaFault(s.Strategy) || s.stormProfileEnabled() && s.Strategy == confirmedExit || s.Profile == stormLoadProfile && s.rollingStrategy()
}

func (s *suite) rollingStrategy() bool {
	return s.Strategy == "production" || s.Strategy == confirmedExit || (s.Strategy == "coalesce" || s.Strategy == "api-only") && s.Rate > 0
}

type pgActivity struct {
	PGConnections int `json:"PGConnections"`
	PGActive      int `json:"PGActive"`
	PGIdle        int `json:"PGIdle"`
	PGIdleTx      int `json:"PGIdleTx"`
	PGLockWait    int `json:"PGLockWait"`
}

func (b *bench) pgActivity(ctx context.Context) (pgActivity, error) {
	const query = `SELECT json_build_object(
 'PGConnections',count(*),
 'PGActive',count(*) FILTER (WHERE state='active'),
 'PGIdle',count(*) FILTER (WHERE state='idle'),
 'PGIdleTx',count(*) FILTER (WHERE state LIKE 'idle in transaction%'),
 'PGLockWait',count(*) FILTER (WHERE wait_event_type='Lock'))` + clients
	v, err := b.compose(ctx, "exec", "-T", b.activePG(), "psql", "-U", "bench", "-Atc", query)
	if err != nil {
		return pgActivity{}, err
	}
	var pg pgActivity
	err = json.Unmarshal([]byte(v), &pg)
	return pg, err
}

type publications struct {
	Attempts, Sent, WorkerAttempts, Repeated, SamePID, CrossPID, MixedWorker int
}

func publicationStats(events []probe.Event) publications {
	var p publications
	seen := make(map[int]bool)
	for _, e := range events {
		switch e.Point {
		case "F01":
			p.Attempts++
			if e.WorkerPublish {
				p.WorkerAttempts++
			}
			if seen[e.PID] {
				p.SamePID = 1
			}
			seen[e.PID] = true
		case "F02":
			p.Sent++
		}
	}
	if len(seen) > 1 {
		p.CrossPID = 1
	}
	if p.WorkerAttempts > 0 && p.WorkerAttempts < p.Attempts {
		p.MixedWorker = 1
	}
	if p.Attempts > 1 {
		p.Repeated = 1
	}
	return p
}

func (p *publications) add(v publications) {
	p.Attempts += v.Attempts
	p.Sent += v.Sent
	p.WorkerAttempts += v.WorkerAttempts
	p.Repeated += v.Repeated
	p.SamePID += v.SamePID
	p.CrossPID += v.CrossPID
	p.MixedWorker += v.MixedWorker
}

type scanSummary struct {
	Peak     int64
	Duration sample
}

func (r *trafficReport) readScans(dir string) error {
	f, err := os.Open(filepath.Join(dir, "scans.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	durations := make([][]int64, len(r.Windows))
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var row probe.Scan
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return err
		}
		for i := range r.Windows {
			w := &r.Windows[i]
			if inside(row.At, w.From, w.Until) {
				w.Scans.Peak = max(w.Scans.Peak, row.Concurrent)
				durations[i] = append(durations[i], row.DurationUS/1000)
				break
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	found := false
	for i, d := range durations {
		if len(d) > 0 {
			found = true
			r.Windows[i].Scans.Duration = summarize(d)
		}
	}
	if !found {
		return errors.New("no worker turn scan samples")
	}
	return nil
}

func (s *suite) capacityMarkdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "\n### Publication and scans · %s\n\n", s.Strategy)
	if s.Strategy == "api-only" {
		out.WriteString("Scans measured on API only. Worker immediate turn scans disabled.\n\n")
	} else {
		out.WriteString("Scans measured on Workers only.\n\n")
	}
	out.WriteString("| Window | Attempts | Sent | Worker attempts | Repeated inputs | Same PID | Cross PID | Worker + other | Scans | Scan peak per PID | Scan P95 ms | Mean messages |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range s.Traffic.Windows {
		p := w.Publications
		fmt.Fprintf(&out, "| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %.2f |\n", w.Name, p.Attempts, p.Sent, p.WorkerAttempts, p.Repeated, p.SamePID, p.CrossPID, p.MixedWorker, w.Scans.Duration.Count, w.Scans.Peak, w.Scans.Duration.P95MS, w.MeanMessages)
	}
	var peak pgActivity
	for _, r := range s.Samples {
		peak.PGConnections = max(peak.PGConnections, r.PGConnections)
		peak.PGActive = max(peak.PGActive, r.PGActive)
		peak.PGIdle = max(peak.PGIdle, r.PGIdle)
		peak.PGIdleTx = max(peak.PGIdleTx, r.PGIdleTx)
		peak.PGLockWait = max(peak.PGLockWait, r.PGLockWait)
	}
	fmt.Fprintf(&out, "\nIndependent PG snapshot maxima across the suite · total %d · active %d · idle %d · idle in transaction %d · waiting on locks %d.\n", peak.PGConnections, peak.PGActive, peak.PGIdle, peak.PGIdleTx, peak.PGLockWait)
	return out.String()
}
