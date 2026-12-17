package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

type shutdownTrace struct {
	Owner  int                  `json:"owner_pid"`
	Next   int                  `json:"next_pid"`
	Stages map[string]time.Time `json:"stages"`
}

func readShutdown(dir string, owner, next int, signal, exit, claim time.Time) (*shutdownTrace, error) {
	tr := &shutdownTrace{owner, next, map[string]time.Time{"signal": signal, "exit": exit}}
	for i, pid := range []int{owner, next} {
		if err := tr.collect(probe.StagePath(dir, pid), i == 0, claim); err != nil {
			return tr, err
		}
	}
	for _, key := range []string{"draining", "unsubscribed", "pollers_wait", "pollers_done", "deliveries_done", "serve_done", "connection_closing", "connection_closed", "database_closed", "consumers_started"} {
		if tr.Stages[key].IsZero() {
			return tr, fmt.Errorf("missing shutdown stage %s", key)
		}
	}
	return tr, nil
}

func (tr *shutdownTrace) collect(path string, owner bool, claim time.Time) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var e probe.Stage
		if err = json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return err
		}
		if owner {
			if e.At.Before(tr.Stages["signal"]) || e.At.After(tr.Stages["exit"]) {
				continue
			}
		} else if e.Name != "consumers_started" || e.At.After(claim) {
			continue
		}
		if e.At.After(tr.Stages[e.Name]) {
			tr.Stages[e.Name] = e.At
		}
	}
	return scanner.Err()
}

func (s *suite) writeShutdown(out *strings.Builder) {
	header := false
	for _, r := range s.Results {
		if r.Phases == nil || r.Phases.Shutdown == nil {
			continue
		}
		if !header {
			out.WriteString("\n### Shutdown stages · ms from SIGTERM\n\n| Case ID | Release | Draining | Unsubscribed | Consumers started | Pollers done | Deliveries done | NATS closed | DB closed | Exit | Redelivery | Takeover |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			header = true
		}
		p := r.Phases
		m := p.Shutdown.Stages
		base := phases{Fault: observed(m["signal"])}
		fmt.Fprintf(out, "| %s | %s |", r.ID, base.offset(observed(m["released"])))
		for _, k := range []string{"draining", "unsubscribed", "consumers_started", "pollers_done", "deliveries_done", "connection_closed", "database_closed", "exit"} {
			fmt.Fprintf(out, " %s |", base.offset(observed(m[k])))
		}
		fmt.Fprintf(out, " %s | %s |\n", base.offset(p.Redelivery), base.offset(p.Takeover))
	}
}

func (tr *shutdownTrace) ordered() bool {
	var previous time.Time
	for _, stage := range []string{"draining", "unsubscribed", "pollers_wait", "pollers_done", "deliveries_done", "serve_done", "exit"} {
		at := tr.Stages[stage]
		if at.IsZero() || at.Before(previous) {
			return false
		}
		previous = at
	}
	return true
}
