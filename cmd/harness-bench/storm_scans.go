package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func addPoolOverlay(dir string, files map[string]string) error {
	for _, path := range []string{ledgerPath, outageCommitPath, directPath, setupTextPath, setupRequestPath, setupHistoryPath} {
		session, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		instrumented, err := stormStages(path, string(session))
		if err != nil {
			return err
		}
		files[path] = filepath.Join(dir, "pool-"+filepath.Base(path))
		if err = os.WriteFile(files[path], []byte(instrumented), 0600); err != nil {
			return err
		}
	}
	const path = "internal/db/db.go"
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	const anchor = "pool, err := pgxpool.NewWithConfig(ctx, poolCfg)"
	src := string(raw)
	if strings.Count(src, anchor) != 1 {
		return errors.New("missing worker pool tracer anchor")
	}
	src = strings.Replace(src, "import (", `import (
 "github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"`, 1)
	src = strings.Replace(src, anchor, "poolCfg.ConnConfig.Tracer=pooltrace.NewTracer()\n "+anchor, 1)
	files[path] = filepath.Join(dir, "db-pool.go")
	return os.WriteFile(files[path], []byte(src), 0600)
}

func (p *stormProof) checkScans(fresh []*stormTurn, strategy string) error {
	var missing int
	for i := range p.Load {
		w := &p.Load[i]
		for _, r := range fresh[:w.Planned] {
			r.mu.Lock()
			stats := publicationStats(r.eventsSeen)
			r.mu.Unlock()
			if stats.Attempts <= stats.WorkerAttempts {
				missing++
			}
			w.Publications.add(stats)
		}
		fresh = fresh[w.Planned:]
		if !w.scanEvidence(strategy) {
			return fmt.Errorf("inconsistent %s scan evidence at %d RPS: %+v", strategy, w.RPS, w.Trace)
		}
	}
	if missing > 0 {
		return fmt.Errorf("%d turns missing API publication", missing)
	}
	return nil
}

func (w stormWindow) scanEvidence(strategy string) bool {
	t := w.Trace
	if t.Triggers <= 0 || t.OtherAcquires <= 0 {
		return false
	}
	if strategy == "api-only" {
		return t.Starts == 0 && t.ScanAcquires == 0 && w.Publications.WorkerAttempts == 0
	}
	if t.Starts <= 0 || t.ScanAcquires <= 0 || t.Peak <= 0 {
		return false
	}
	return strategy == confirmedExit || strategy == "production" || strategy == "coalesce" && t.Peak == 1
}

func (p *stormProof) writeScanReport(out *strings.Builder) {
	out.WriteString("\n### Worker turn scans and PostgreSQL acquisitions\n\nPublication counts follow the new turns through drain or the failure cutoff. Scan counters cover the injection window. Slow acquisitions took at least 1 ms. Acquisition totals include connection setup and scheduling.\n\n| RPS | API / worker attempts | Repeated turns / cross PID | Triggers / scans / peak | Scan acquisitions / slow / total ms | Other acquisitions / slow / total ms |\n|---:|---:|---:|---:|---:|---:|\n")
	for _, w := range p.Load {
		a, t := w.Publications, w.Trace
		fmt.Fprintf(out, "| %d | %d/%d | %d/%d | %d/%d/%d | %d/%d/%.2f | %d/%d/%.2f |\n", w.RPS, a.Attempts-a.WorkerAttempts, a.WorkerAttempts, a.Repeated, a.CrossPID, t.Triggers, t.Starts, t.Peak, t.ScanAcquires, t.ScanSlow, float64(t.ScanUS)/1000, t.OtherAcquires, t.OtherSlow, float64(t.OtherUS)/1000)
	}
}
