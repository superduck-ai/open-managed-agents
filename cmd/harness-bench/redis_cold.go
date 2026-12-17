package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (b *bench) crashRedisWorkers(ctx context.Context, t *trial, owner int, proof *redisCrashProof) error {
	steps := []replacement{{Name: "w1", Old: owner}}
	if b.strategy == redisColdStart {
		for _, name := range []string{"w2", "w3"} {
			state, err := b.runtime(name)
			if err != nil || b.children[state.PID] == nil || b.children[state.PID].name != name {
				return errors.Join(err, errors.New("missing cold start target"))
			}
			steps = append(steps, replacement{Name: name, Old: state.PID})
		}
	}
	if err := b.killWave(ctx, t, steps); err != nil {
		return err
	}
	if b.strategy == redisColdStart {
		proof.ColdWorkers = steps
		for _, step := range steps {
			dir := filepath.Join(b.dir, step.Name)
			if err := os.Rename(dir, dir+"-retired"); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if err := b.restoreWave(ctx, steps); err != nil {
			return fmt.Errorf("cold workers unavailable during Redis outage: %w", err)
		}
	}
	proof.Worker = steps[0]
	return nil
}

func (p *redisOutageReport) checkColdWorkers(rows []localityRow) error {
	c := p.Crash
	if len(c.ColdWorkers) != 3 {
		return errors.New("missing cold workers")
	}
	counts := make(map[int]int)
	for _, w := range c.ColdWorkers {
		if w.New <= 0 || !w.Signal.After(p.Down) || !w.Exit.After(w.Signal) || !w.Ready.After(w.Exit) || !w.Ready.Before(c.Takeover) {
			return errors.New("invalid cold start window")
		}
		counts[w.New] = 0
	}
	if _, ok := counts[c.Survivor]; !ok || len(counts) != 3 {
		return errors.New("recovery did not use a cold worker")
	}
	for _, w := range c.ColdWorkers {
		if _, ok := counts[w.Old]; ok {
			return errors.New("old PID survived cold start")
		}
	}
	for _, r := range rows {
		if r.Sent.After(p.Down) && r.End.Before(p.Restart) {
			if _, ok := counts[r.PID]; !ok || r.Route != "global" {
				return errors.New("unexpected offline route or worker")
			}
			counts[r.PID]++
		}
	}
	for pid, n := range counts {
		if n == 0 {
			return fmt.Errorf("cold worker %d did not consume global turns", pid)
		}
	}
	c.GlobalByPID = counts
	return nil
}
