package main

import (
	"testing"
)

func TestLedgerRejectsIncompleteAttempts(t *testing.T) {
	for _, p := range []ledgerProof{
		{Armed: 1, Facts: 1, Ends: 1},
		{Armed: 1, Facts: 1, Ends: 1, Closed: 1},
		{Armed: 1, Facts: 1, Ends: 1, Closed: 1, Observed: 1, Priced: 1},
		{Armed: 1, Facts: 1, Ends: 1, Closed: 1, Observed: 1, Forced: 1},
	} {
		if p.check("baseline", false, 1, 10, 5) == nil {
			t.Fatal(p)
		}
	}
	p := ledgerProof{Armed: 2, Priced: 2, Facts: 2, Closed: 2, Forced: 2, Observed: 2, Ends: 2}
	if p.check(closeRollback, true, 2, 10, 5) == nil {
		t.Fatal("missed usage loss")
	}
	if err := p.check(closeRollback, true, 2, 20, 10); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerProfiles(t *testing.T) {
	for _, profile := range []string{ledgerProfile, pricedProfile} {
		args := []string{"run", "--profile", profile}
		if _, err := parse(append(args, "--case", "F07")); err == nil {
			t.Fatal(profile)
		}
		s, err := parse(args)
		if err != nil || len(s.Tasks) != 4 || s.validate() == nil {
			t.Fatal(profile, err)
		}
		for i, task := range s.Tasks {
			if task.Fault != ledgerCases[i] || task.Turns != 1 {
				t.Fatal(task)
			}
		}
	}
}
