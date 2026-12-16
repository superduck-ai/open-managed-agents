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
	Shard  int                  `json:"shard"`
	Stages map[string]time.Time `json:"stages"`
}

func readShutdown(dir string, owner, next, shard int, signal, exit, claim time.Time) (*shutdownTrace, error) {
	tr := &shutdownTrace{owner, next, shard, map[string]time.Time{"signal": signal, "exit": exit}}
	for _, pid := range []int{owner, next} {
		if err := tr.collect(probe.StagePath(dir, pid), pid == owner, claim); err != nil {
			return tr, err
		}
	}
	for _, key := range []string{"watch_stop_start", "watch_stop_end", "kv_delete_start", "pollers_wait", "pollers_done", "deliveries_done", "serve_done", "connection_closing", "connection_closed", "database_closed", "shard_start"} {
		if tr.Stages[key].IsZero() {
			return tr, fmt.Errorf("missing shutdown stage %s", key)
		}
	}
	if tr.Stages["kv_deleted"].IsZero() {
		return tr, fmt.Errorf("KV deletion not confirmed")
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
			if e.Shard != -1 || e.At.Before(tr.Stages["signal"]) || e.At.After(tr.Stages["exit"]) {
				continue
			}
		} else if e.Name != "shard_start" || e.Shard != tr.Shard || e.At.After(claim) {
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
			out.WriteString("\n### Shutdown stages · ms from SIGTERM\n\n| Case ID | Release | Watch returned | Watch result | KV deleted | Shard start | Pollers done | Deliveries done | NATS closed | DB closed | Exit | Redelivery | Takeover |\n|---|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			header = true
		}
		p := r.Phases
		m := p.Shutdown.Stages
		base := phases{Fault: observed(m["signal"])}
		fmt.Fprintf(out, "| %s | %s | %s | %s |", r.ID, base.offset(observed(m["released"])), base.offset(observed(m["watch_stop_end"])), p.Shutdown.watchResult())
		for _, k := range []string{"kv_deleted", "shard_start", "pollers_done", "deliveries_done", "connection_closed", "database_closed", "exit"} {
			fmt.Fprintf(out, " %s |", base.offset(observed(m[k])))
		}
		fmt.Fprintf(out, " %s | %s |\n", base.offset(p.Redelivery), base.offset(p.Takeover))
	}
}

func (tr *shutdownTrace) watchResult() string {
	for _, key := range []string{"watch_already_closed", "watch_stop_timeout", "watch_stop_failed"} {
		if !tr.Stages[key].IsZero() {
			return key
		}
	}
	return "ok"
}

func (tr *shutdownTrace) ordered(strategy string) bool {
	m := tr.Stages
	if strategy == "watch-first" {
		return !m["watch_stop_end"].After(m["kv_delete_start"])
	}
	return !m["kv_deleted"].After(m["watch_stop_start"])
}
