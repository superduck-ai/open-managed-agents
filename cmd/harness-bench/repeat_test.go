package main

import (
	"testing"
)

func TestRepeatDrainPlan(t *testing.T) {
	s, err := parse([]string{"run", "--case", "repeat-global,repeat-direct", "--seed", "42"})
	if err != nil || len(s.Tasks) != 2 || s.validate() == nil {
		t.Fatal(s, err)
	}
	for _, p := range s.Tasks {
		if !p.usesV2Runner() || !repeatDrain(p.Fault) || finishInDrain(p.Fault) || directDrain(p.Fault) != (p.Turns == 2) {
			t.Fatal(p)
		}
	}
}
