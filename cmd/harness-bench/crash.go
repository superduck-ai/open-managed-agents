package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var crashCases = []string{"crash-single", "crash-repeat", "crash-pair", "crash-all"}

type crashStep struct {
	Owner, Next            int
	Epoch, NextEpoch       int64
	Delivery, NextDelivery uint64
	LeaseBlocks            int
	Takeover               time.Time
	RecoveryWake           bool
}

func verifyLeaseBlock(prev, block, next probe.Event) error {
	if block.ReceivedAt == nil || block.ReceivedAt.Before(prev.At) || block.At.Before(*block.ReceivedAt) || block.At.After(next.At) {
		return errors.New("lease conflict outside takeover interval")
	}
	if block.Lease.Ref != prev.Lease.Ref || block.Lease.Ref != next.Lease.Ref || !redelivered(prev, block) || !(recoveryWake(prev, next) || redelivered(block, next)) {
		return errors.New("lease conflict on unrelated delivery")
	}
	earliest := block.ReceivedAt.Add(time.Duration(block.RemainingMS-1) * time.Millisecond)
	if next.At.Before(earliest) {
		return errors.New("takeover before observed lease expiry")
	}
	return nil
}

func crashEvidence(events, owners []probe.Event) ([]crashStep, error) {
	if len(owners) < 2 {
		return nil, errors.New("missing takeover")
	}
	var steps []crashStep
	claims, commits, blocked := 0, 0, 0
	for _, e := range events {
		if e.Lease.Ref != owners[0].Lease.Ref {
			continue
		}
		switch e.Point {
		case "busy":
			if claims > 0 && claims < len(owners) && e.RemainingMS > 0 {
				if err := verifyLeaseBlock(owners[claims-1], e, owners[claims]); err != nil {
					return nil, err
				}
				blocked++
			}
		case "claim":
			if claims >= len(owners) || e.PID != owners[claims].PID || e.Lease != owners[claims].Lease || e.Delivery != owners[claims].Delivery {
				return nil, errors.New("unexpected crash owner")
			}
			if claims > 0 {
				prev := owners[claims-1]
				if !isTakeover(prev, e) || blocked == 0 {
					return nil, errors.New("missing lease conflict or fenced takeover")
				}
				steps = append(steps, crashStep{prev.PID, e.PID, prev.Lease.Epoch, e.Lease.Epoch, prev.Delivery, e.Delivery, blocked, e.At, recoveryWake(prev, e)})
				blocked = 0
			}
			claims++
		case "model-commit":
			last := owners[len(owners)-1]
			if claims != len(owners) || e.PID != last.PID || e.Lease.Epoch != last.Lease.Epoch {
				return nil, errors.New("unexpected crash writer")
			}
			commits++
		}
	}
	if commits != 1 || claims != len(owners) {
		return nil, fmt.Errorf("incomplete crash evidence: %d claims, %d commits", claims, commits)
	}
	return steps, nil
}

func (b *bench) crash(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	owner, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	seed, err := strconv.ParseUint(t.ID, 16, 64)
	if err != nil {
		return zero, err
	}
	rng := rand.New(rand.NewPCG(seed, 312))
	owners := []probe.Event{owner}
	waves, width := crashPattern(t.Fault)
	for range waves {
		if _, err = t.wait(ctx, "partial", 15*time.Second); err != nil {
			return t.confirmed, err
		}
		if err = b.crashWave(ctx, t, owner, width, rng); err != nil {
			return t.confirmed, err
		}
		owner, err = t.redelivery(ctx, owner, "claim")
		if err != nil {
			return t.confirmed, err
		}
		owners = append(owners, owner)
	}
	t.release()
	if _, err = t.wait(ctx, "F07", 30*time.Second); err != nil {
		return t.confirmed, err
	}
	if err = b.verify(ctx, t, s, []string{id}); err != nil {
		return t.confirmed, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.crashes, err = crashEvidence(t.eventsSeen, owners)
	return t.confirmed, err
}

func (b *bench) crashWave(ctx context.Context, t *trial, owner probe.Event, width int, rng *rand.Rand) error {
	if err := b.membership(ctx, 3); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(100+rng.IntN(1901)) * time.Millisecond):
	}
	names := []string{"w1", "w2", "w3"}
	p := b.children[owner.PID]
	if p == nil || !slices.Contains(names, p.name) {
		return errors.New("unrecognized crash owner")
	}
	i := slices.Index(names, p.name)
	names[0], names[i] = names[i], names[0]
	if rng.IntN(2) == 1 {
		names[1], names[2] = names[2], names[1]
	}
	names = names[:width]
	steps := make([]replacement, width)
	for i, name := range names {
		state, err := b.runtime(name)
		if err != nil {
			return err
		}
		child := b.children[state.PID]
		if child == nil || child.name != name || i == 0 && state.PID != owner.PID {
			return errors.New("crash target changed")
		}
		steps[i] = replacement{Name: name, Old: state.PID}
	}
	if err := b.killAtInput(ctx, t, steps); err != nil {
		return err
	}
	if err := b.membership(ctx, 3-width); err != nil {
		return err
	}
	if err := b.restoreWave(ctx, steps); err != nil {
		return err
	}
	t.replacements = append(t.replacements, steps...)
	return nil
}

func (b *bench) restoreWave(ctx context.Context, steps []replacement) error {
	for _, step := range steps {
		if err := b.start(ctx, step.Name); err != nil {
			return err
		}
	}
	if err := b.membership(ctx, 3); err != nil {
		return err
	}
	for i, step := range steps {
		name := step.Name
		state, err := b.runtime(name)
		if err != nil {
			return err
		}
		if state.PID == steps[i].Old || b.children[state.PID] == nil || b.children[state.PID].name != name {
			return errors.New("missing crash replacement")
		}
		steps[i].New = state.PID
		steps[i].Ready = time.Now()
	}
	return nil
}

func (b *bench) killWave(ctx context.Context, t *trial, steps []replacement) error {
	for i := range steps {
		step := &steps[i]
		step.Signal = time.Now()
		if err := b.children[step.Old].cmd.Process.Kill(); err != nil {
			return err
		}
	}
	for i := range steps {
		step := &steps[i]
		p := b.children[step.Old]
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("crash exit timeout")
		case <-p.done:
		}
		step.Exit = time.Now()
		status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
			return errors.New("SIGKILL not confirmed")
		}
		delete(b.children, step.Old)
		t.confirm(step.Exit)
		b.sim.log.add("faults", t.ID, fmt.Sprintf("%s SIGKILL pid=%d", step.Name, step.Old))
	}
	return nil
}

func (s *suite) crashReport() string {
	if s.Profile != "crash" {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n### SIGKILL · acting owner and takeover\n\n| Case | Owner → next PID | Epoch | Delivery | Lease conflicts | Exit to takeover ms |\n|---|---|---|---|---:|---:|\n")
	for _, r := range s.Results {
		for _, c := range r.Crashes {
			i := slices.IndexFunc(r.Replacements, func(v replacement) bool { return v.Old == c.Owner })
			if i >= 0 {
				fmt.Fprintf(&out, "| %s | %d → %d | %d → %d | %d → %d | %d | %d |\n", r.Fault, c.Owner, c.Next, c.Epoch, c.NextEpoch, c.Delivery, c.NextDelivery, c.LeaseBlocks, c.Takeover.Sub(r.Replacements[i].Exit).Milliseconds())
			}
		}
	}
	return out.String()
}

func crashPattern(fault string) (waves, width int) {
	switch fault {
	case "crash-single":
		return 1, 1
	case "crash-repeat":
		return 2, 1
	case "crash-pair":
		return 1, 2
	case "crash-all":
		return 1, 3
	}
	return 0, 0
}

func crashReplacements() int {
	n := 0
	for _, fault := range crashCases {
		waves, width := crashPattern(fault)
		n += waves * width
	}
	return n
}

func (r outcome) validCrash() bool {
	waves, width := crashPattern(r.Fault)
	if waves == 0 || len(r.Replacements) != waves*width || len(r.Crashes) != waves || !r.Phases.validTakeover() {
		return false
	}
	for i, c := range r.Crashes {
		group := r.Replacements[i*width : (i+1)*width]
		if c.Owner != group[0].Old || c.Next == c.Owner || c.LeaseBlocks < 1 || c.NextEpoch <= c.Epoch || c.NextDelivery == 0 || !c.RecoveryWake && c.NextDelivery <= c.Delivery || c.Takeover.Before(group[0].Exit) {
			return false
		}
		if i > 0 {
			prev := r.Crashes[i-1]
			if prev.Next != c.Owner || prev.NextEpoch != c.Epoch || prev.NextDelivery != c.Delivery || group[0].Signal.Before(prev.Takeover) {
				return false
			}
		}
		names := map[string]bool{}
		for _, v := range group {
			if names[v.Name] || v.Old <= 0 || v.New <= 0 || v.Old == v.New || v.Signal.IsZero() || v.Exit.Before(v.Signal) || v.Ready.Before(v.Exit) || v.Old == c.Next {
				return false
			}
			names[v.Name] = true
		}
	}
	return true
}

func (s *suite) validateCrashes() error {
	if s.Traffic == nil || len(s.Results) != len(crashCases)*s.Rounds || len(s.Samples) != len(s.Results)+2 || s.Samples[len(s.Samples)-1].Messages != 0 {
		return errors.New("missing crash load, rounds or drain")
	}
	if err := s.checkLoad(); err != nil {
		return err
	}
	previous := map[string]int{}
	for i, r := range s.Results {
		if r.Fault != crashCases[i%len(crashCases)] || !r.validCrash() {
			return fmt.Errorf("missing crash evidence for %s", r.ID)
		}
		for _, v := range r.Replacements {
			if old := previous[v.Name]; old != 0 && old != v.Old {
				return errors.New("crash PID discontinuity")
			}
			previous[v.Name] = v.New
		}
	}
	return nil
}
