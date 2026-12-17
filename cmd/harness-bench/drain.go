package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

const (
	drainGlobal        = "drain-global"
	drainDirect        = "drain-direct"
	drainDirectTimeout = "drain-direct-timeout"
	drainHold          = 9 * time.Second
)

func directDrain(name string) bool {
	return name == drainDirect || name == drainDirectTimeout || name == repeatDirect
}
func finishInDrain(name string) bool { return name == drainGlobal || name == drainDirect }
func drainCase(name string) bool {
	return name == repeatGlobal || name == "graceful" || name == drainGlobal || directDrain(name)
}

func (t *trial) checkDrain(owner probe.Event) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	route := "global"
	if directDrain(t.Fault) {
		route = "direct"
	}
	if t.shutdown == nil || !t.shutdown.ordered() || owner.Lease.Ref.UUID != t.finalTurn || owner.Lease.Epoch <= 0 || owner.Route != route {
		return errors.New("invalid draining owner or shutdown order")
	}
	m := t.shutdown.Stages
	if err := checkGrace(m, finishInDrain(t.Fault)); err != nil {
		return err
	}
	var claims, commits, completed, released []probe.Event
	for _, e := range t.eventsSeen {
		if e.Lease.Ref != owner.Lease.Ref {
			continue
		}
		switch e.Point {
		case "claim":
			claims = append(claims, e)
		case "released":
			released = append(released, e)
		case "model-commit":
			commits = append(commits, e)
		case "direct-end", "global-ack":
			if e.Point == "global-ack" || e.SettledState == "completed" {
				completed = append(completed, e)
			}
		}
	}
	expected := 1
	if !finishInDrain(t.Fault) {
		expected = 2
	}
	if len(claims) != expected || len(released) != expected-1 || len(commits) != 1 || len(completed) != 1 {
		return fmt.Errorf("drain evidence claims=%d releases=%d commits=%d completions=%d", len(claims), len(released), len(commits), len(completed))
	}
	last := claims[expected-1]
	commit := commits[0]
	if commit.At.Before(last.At) || commit.PID != last.PID || commit.Lease != last.Lease || completed[0].PID != last.PID || completed[0].At.Before(commit.At) {
		return errors.New("wrong drain writer or completion")
	}
	if finishInDrain(t.Fault) && (commit.At.Sub(m["signal"]) < drainHold || completed[0].At.After(m["deliveries_done"])) {
		return errors.New("turn did not finish during drain")
	}
	m["model_commit"] = commit.At
	m["completion"] = completed[0].At
	return nil
}

func checkGrace(m map[string]time.Time, finish bool) error {
	start, expiry := m["grace_start"], m["grace_expired"]
	if start.IsZero() || m["signal"].IsZero() || start.Before(m["signal"]) || m["renewed"].Before(start) || m["unsubscribed"].After(m["renewed"]) {
		return errors.New("missing lease renewal after stopping admission")
	}
	if finish {
		if !expiry.IsZero() || !m["released"].IsZero() {
			return errors.New("unexpected drain timeout")
		}
		return nil
	}
	elapsed := expiry.Sub(start)
	if elapsed < 10*time.Second || elapsed > 11*time.Second || m["released"].Before(expiry) {
		return fmt.Errorf("invalid grace expiry or release after %v", elapsed)
	}
	return nil
}
