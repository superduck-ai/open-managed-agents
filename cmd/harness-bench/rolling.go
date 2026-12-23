package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

type replacement struct {
	Name   string    `json:"worker"`
	Old    int       `json:"old_pid"`
	New    int       `json:"new_pid"`
	Signal time.Time `json:"signal_at"`
	Exit   time.Time `json:"exit_at"`
	Ready  time.Time `json:"converged_at"`
}

func (s *suite) checkLoadRounds(explicit bool) error {
	if s.Profile != "crash" {
		if explicit {
			return fmt.Errorf("%s does not support --rounds", s.Profile)
		}
		return nil
	}
	if !explicit {
		s.Rounds = 1
	}
	if s.Rounds < 1 || s.Rounds > math.MaxInt/crashReplacements() {
		return errors.New("invalid crash cycle count")
	}
	return nil
}

func (s *suite) fixedRateProfile(rate bool) bool {
	if rate && s.Profile == stormLoadProfile {
		return true
	}
	for _, p := range []string{"infra-load", "crash", apiFailoverProfile, oomProfile, netChaosProfile, chaosLoadProfile, longCompactionProfile} {
		if s.Profile == p {
			return true
		}
	}
	return false
}

func (s *suite) checkRounds(flags *flag.FlagSet, command, scenario string) error {
	if s.Profile == localityProfile || s.Profile == perfMatrixProfile {
		if command != "run" || scenario != "" || s.RecoveryOnly {
			return errors.New("locality requires run without --case or --recovery-only")
		}
		return nil
	}
	explicit, rate := false, false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "rps" {
			rate = true
		}
		if f.Name == "rounds" {
			explicit = true
		}
	})
	if s.fixedRateProfile(rate) {
		if command != "run" || scenario != "" || s.Rate < 1 || s.Rate > maxRate || !s.fixedStrategy() || s.RecoveryOnly {
			return fmt.Errorf("%s requires run, a supported strategy and --rps 1..64 without --case", s.Profile)
		}
		return s.checkLoadRounds(explicit)
	}
	if rate && (s.Profile != "rolling" || s.Rate < 1 || s.Rate > maxRate) {
		return fmt.Errorf("--rps requires rolling and a rate of 1 to %d", maxRate)
	}
	if s.Profile == "rolling" {
		if command != "run" || scenario != "" || s.Rounds < 1 || !s.rollingStrategy() {
			return errors.New("rolling requires run, positive rounds, production or a scan strategy with traffic, and no --case")
		}
	} else if explicit {
		return errors.New("--rounds requires run --profile rolling")
	}
	return nil
}

func (b *bench) roll(ctx context.Context, t *trial, owner probe.Event) error {
	for i, name := range []string{"w1", "w2", "w3"} {
		step, err := b.replaceWorker(ctx, t, name, owner)
		t.replacements = append(t.replacements, step)
		if err != nil {
			return fmt.Errorf("replace %s: %w", name, err)
		}
		if err = b.canary(ctx, t, i); err != nil {
			return err
		}
	}
	return t.verifyRoll(owner)
}

func (b *bench) replaceWorker(ctx context.Context, t *trial, name string, owner probe.Event) (replacement, error) {
	step := replacement{Name: name}
	state, err := b.runtime(name)
	if err != nil {
		return step, err
	}
	step.Old = state.PID
	step.Signal = time.Now()
	if err = b.retire(ctx, t, step.Old); err != nil {
		return step, err
	}
	step.Exit = time.Now()
	if step.Old == owner.PID {
		if err = b.confirmHandoff(ctx, t, owner, step.Signal, step.Exit); err != nil {
			return step, err
		}
		if _, err = t.wait(ctx, "F07", 30*time.Second); err != nil {
			return step, err
		}
	}
	if err = b.start(ctx, name); err != nil {
		return step, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return step, err
	}
	state, err = b.runtime(name)
	if err != nil {
		return step, err
	}
	step.New = state.PID
	p := b.children[step.New]
	if p == nil || p.name != name || step.New == step.Old {
		return step, errors.New("replacement process not observed")
	}
	step.Ready = time.Now()
	return step, nil
}

func (t *trial) verifyRoll(owner probe.Event) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.shutdown == nil || !validRoll(t.replacements, owner.PID) {
		return errors.New("incomplete rotation")
	}
	claims, commits := 0, 0
	for _, e := range t.eventsSeen {
		if e.Lease.Ref.UUID != owner.Lease.Ref.UUID {
			continue
		}
		switch e.Point {
		case "claim":
			claims++
		case "model-commit":
			if e.PID != t.shutdown.Next {
				return errors.New("unexpected writer after handoff")
			}
			commits++
		}
	}
	if claims != 2 || commits != 1 {
		return fmt.Errorf("unexpected rolling outcome: %d claims, %d model commits", claims, commits)
	}
	return nil
}

func validRoll(steps []replacement, owner int) bool {
	if len(steps) != 3 {
		return false
	}
	ids := map[int]bool{}
	found := false
	var last time.Time
	for i, p := range steps {
		if p.Name != fmt.Sprintf("w%d", i+1) || p.Signal.IsZero() || p.Signal.Before(last) || p.Exit.Before(p.Signal) || p.Ready.Before(p.Exit) {
			return false
		}
		for _, pid := range []int{p.Old, p.New} {
			if pid <= 0 || ids[pid] {
				return false
			}
			ids[pid] = true
		}
		found = found || p.Old == owner
		last = p.Ready
	}
	return found
}

func (r outcome) validRolling() bool {
	p := r.Phases
	if !p.validTakeover() || p.Shutdown == nil || !validRoll(r.Replacements, p.Shutdown.Owner) {
		return false
	}
	m := p.Shutdown.Stages
	for _, step := range r.Replacements {
		if step.Old == p.Shutdown.Owner {
			return step.Signal.Equal(m["signal"]) && !m["released"].Before(step.Signal) && !p.Redelivery.Before(m["released"]) && !p.Takeover.After(step.Ready)
		}
	}
	return false
}

func (s *suite) rollingReport() string {
	if s.Profile != "rolling" {
		return ""
	}
	var out strings.Builder
	var takeovers, canaries, restarts []int64
	for _, r := range s.Results {
		if r.Failure != "" || !r.validRolling() {
			continue
		}
		p := r.Phases
		takeovers = append(takeovers, p.Takeover.Sub(p.Shutdown.Stages["signal"]).Milliseconds())
		canaries = append(canaries, r.CanaryMS...)
		for _, step := range r.Replacements {
			restarts = append(restarts, step.Ready.Sub(step.Signal).Milliseconds())
		}
	}
	fmt.Fprintf(&out, "\n%d verified rotations, %d worker replacements, %d independent sessions.\n", len(takeovers), len(restarts), len(canaries))
	for _, metric := range []struct {
		name   string
		values []int64
	}{
		{"Owner SIGTERM to takeover", takeovers}, {"Worker SIGTERM to worker readiness", restarts}, {"Independent session", canaries},
	} {
		if len(metric.values) > 0 {
			st := summarize(metric.values)
			fmt.Fprintf(&out, "\n- %s (ms) · p50 %d · p95 %d · max %d", metric.name, st.P50MS, st.P95MS, st.MaxMS)
		}
	}
	if len(s.Samples) > 1 {
		fmt.Fprintf(&out, "\n\nKV consumers %d → %d.\n", s.Samples[0].KVConsumers, s.Samples[len(s.Samples)-1].KVConsumers)
	}
	return out.String()
}

func (s *suite) validateRotations() error {
	if s.Rate > 0 && s.Traffic == nil {
		return errors.New("missing rolling traffic")
	}
	if len(s.Results) != s.Rounds || len(s.Samples) != s.Rounds+2 {
		return errors.New("incomplete rolling rounds or resource evidence")
	}
	for i, r := range s.Results {
		if r.Fault != "rolling" || len(r.Replacements) != 3 {
			return fmt.Errorf("incomplete rotation %d", i+1)
		}
		if i == 0 {
			continue
		}
		prev := s.Results[i-1].Replacements
		for j, step := range r.Replacements {
			if step.Old != prev[j].New || step.Signal.Before(prev[2].Ready) {
				return fmt.Errorf("rotation %d lost continuity for %s", i+1, step.Name)
			}
		}
	}
	return nil
}
