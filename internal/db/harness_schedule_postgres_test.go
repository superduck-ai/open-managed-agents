//go:build integration

package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type harnessSchedule struct {
	Model  string          `json:"model"`
	Prefix json.RawMessage `json:"prefix"`
	Pair   [2]string       `json:"pair"`
}

func TestHarnessSchedulePostgres(t *testing.T) {
	path := os.Getenv("HARNESS_SCHEDULE")
	if path == "" {
		t.Skip("use just model-search to supply a Quint schedule")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plan harnessSchedule
	if err = json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	switch plan.Model {
	case "metering":
		r := meteringReplay{budgetHarnessReplay: budgetHarnessReplay{t: t}}
		runHarnessSchedule(t, plan, r.apply, r.observe, r.race)
	case "renewal":
		r := renewalReplay{t: t}
		runHarnessSchedule(t, plan, r.apply, r.observe, r.race)
	case "commitUnknown":
		r := unknownCommitReplay{t: t}
		runHarnessSchedule(t, plan, r.apply, r.observe, r.race)
	case "budgetHarness":
		r := budgetHarnessReplay{t: t}
		runHarnessSchedule(t, plan, r.apply, r.observe, r.race)
	case "queueCancel":
		r := queueCancelReplay{t: t}
		runHarnessSchedule(t, plan, r.apply, r.observe, r.race)
	default:
		t.Fatalf("unknown schedule model %q", plan.Model)
	}
}

func runHarnessSchedule[T any](t *testing.T, plan harnessSchedule, apply func(harnesstrace.Command) error, observe func() (T, error), race func([2]string) (bool, error)) {
	t.Helper()
	source, err := os.ReadFile("../../specs/cloud-harness/" + plan.Model + ".qnt")
	if err != nil {
		t.Fatal(err)
	}
	if err = harnesstrace.ReplayPrefix(plan.Model, source, plan.Prefix, apply, observe); err != nil {
		t.Fatal(err)
	}
	reversed, err := race(plan.Pair)
	if err != nil {
		t.Fatal(err)
	}
	got, err := observe()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("schedule reversed=%t got=%s", reversed, raw)
}

func raceHarnessActions(first, second func() error) (error, error) {
	start := make(chan struct{})
	ready := make(chan struct{})
	result := make(chan error, 1)
	go func() { close(ready); <-start; result <- first() }()
	<-ready
	close(start)
	secondErr := second()
	return <-result, secondErr
}

func (r *budgetHarnessReplay) race(pair [2]string) (bool, error) {
	switch pair {
	case [2]string{"park", "raiseLimit"}:
		var parked bool
		parkErr, raiseErr := raceHarnessActions(func() error {
			var err error
			parked, err = r.store.ParkHarnessBudget(r.t.Context(), r.initial)
			return err
		}, func() error { _, err := r.limit(100); return err })
		r.denied = false
		return !parked, errors.Join(parkErr, raiseErr)
	case [2]string{"start", "reach"}, [2]string{"start", "raiseLimit"}:
		startErr, limitErr := raceHarnessActions(func() error { return r.apply(harnesstrace.Command{Op: "start"}) }, func() error { return r.apply(harnesstrace.Command{Op: pair[1]}) })
		return r.denied == (pair[1] == "reach"), errors.Join(startErr, limitErr)
	default:
		return false, fmt.Errorf("unsupported budget race %q", pair)
	}
}

func (r *queueCancelReplay) race(pair [2]string) (bool, error) {
	switch pair {
	case [2]string{"commit", "interrupt"}:
		commitErr, interruptErr := raceHarnessActions(func() error { return r.finish(0) }, func() error { return r.interrupt("") })
		r.claims[0] = HarnessTurnClaim{}
		if errors.Is(commitErr, ErrWorkerEpochMismatch) {
			return true, interruptErr
		}
		return false, errors.Join(commitErr, interruptErr)
	case [2]string{"publish", "interrupt"}:
		publishErr, interruptErr := raceHarnessActions(func() error { return r.apply(harnesstrace.Command{Op: "publish"}) }, func() error { return r.interrupt("") })
		return false, errors.Join(publishErr, interruptErr)
	default:
		return false, fmt.Errorf("unsupported queue race %q", pair)
	}
}
