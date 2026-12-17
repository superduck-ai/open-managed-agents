package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const stormActivity = `SELECT json_build_object('stamp', (extract(epoch from clock_timestamp())*1000000)::bigint,
 'events', coalesce(json_object_agg(reason,n),'{}'::json)) FROM (
 SELECT CASE WHEN state like 'idle in transaction%' THEN 'idle-tx'
 WHEN wait_event_type IS NULL THEN 'active'
 ELSE wait_event_type || '/' || wait_event END AS reason,count(*) AS n` + clients + `
 AND (state='active' OR state like 'idle in transaction%') GROUP BY 1) sample`

type waitPoint struct {
	Backends map[string]string `json:"backends,omitempty"`
	At       time.Time         `json:"at"`
	Stamp    int64             `json:"stamp"`
	Events   map[string]int    `json:"events"`
}

type waitEvidence struct {
	Samples  int
	MaxGapUS int64
	Counts   map[string]int
}

type waitProbe struct {
	points []waitPoint
	done   chan struct{}
	err    error
}

func (b *bench) startWaitProbe(ctx context.Context) (*waitProbe, error) {
	if !b.stormLoad {
		return nil, nil
	}
	return b.activityProbe(ctx, stormActivity+"\n"+`\watch i=0.003 c=1200`+"\n")
}

func (b *bench) activityProbe(ctx context.Context, script string) (*waitProbe, error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "-p", b.project, "-f", "deploy/docker-compose/harness-bench.yaml", "exec", "-T", "postgres", "psql", "-U", "bench", "-XqAt", "-v", "ON_ERROR_STOP=1")
	cmd.Stdin = strings.NewReader(script)
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	monitor := &waitProbe{done: make(chan struct{})}
	ready := make(chan struct{})
	go func() {
		defer close(monitor.done)
		scan := bufio.NewScanner(pipe)
		for scan.Scan() {
			line := scan.Bytes()
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			point := waitPoint{At: time.Now()}
			if e := json.Unmarshal(line, &point); e != nil {
				monitor.err = e
				continue
			}
			monitor.points = append(monitor.points, point)
			if len(monitor.points) == 2 {
				close(ready)
			}
		}
		monitor.err = errors.Join(monitor.err, scan.Err(), cmd.Wait())
	}()
	select {
	case <-ready:
		return monitor, nil
	case <-monitor.done:
		return nil, errors.Join(errors.New("PostgreSQL sampler stopped before release"), monitor.err)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *bench) finishWaitProbe(m *waitProbe, w *waitEvidence, lo, hi time.Time) error {
	<-m.done
	if m.err != nil {
		return m.err
	}
	w.Counts = map[string]int{}
	var prev int64
	for _, p := range m.points {
		if p.At.Before(lo) {
			prev = p.Stamp
			continue
		}
		w.MaxGapUS = max(w.MaxGapUS, p.Stamp-prev)
		if !p.At.Before(hi) {
			if w.Samples < 2 {
				return errors.New("insufficient release activity samples")
			}
			return nil
		}
		prev = p.Stamp
		b.sim.log.add("pg-waits", "cluster", p)
		w.Samples++
		for k, n := range p.Events {
			w.Counts[k] += n
		}
	}
	return errors.New("PostgreSQL samples ended before drain")
}

func (w waitEvidence) write(out *strings.Builder) {
	fmt.Fprintf(out, "\n### PostgreSQL activity at release\n\n%d samples by host receipt time. Maximum server sample gap %.3f ms. Counts cover backend observations across the isolated database, excluding the observer. Short waits can be missed.\n\n", w.Samples, float64(w.MaxGapUS)/1000)
	var names []string
	for k := range w.Counts {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		fmt.Fprintf(out, "- %s %d\n", k, w.Counts[k])
	}
}
