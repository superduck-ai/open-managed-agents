package main

import "testing"

func TestConfirmedExitScope(t *testing.T) {
	for _, args := range [][]string{{"--case", "graceful"}, {"--case", "sticky-recovery,baseline"}, {"--profile", "accepted"}, {"--case", "sticky-recovery", "--recovery-only"}} {
		if _, err := parse(append([]string{"run", "--strategy", confirmedExit}, args...)); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := parse([]string{"run", "--case", stickyRecovery, "--strategy", confirmedExit}); err != nil {
		t.Fatal(err)
	}
}

func TestConfirmedExitProfiles(t *testing.T) {
	for _, args := range [][]string{{"--profile", "rolling", "--rounds", "1", "--rps", "10"}, {"--profile", "storm"}, {"--profile", "storm-load", "--rps", "20"}} {
		if _, err := parse(append([]string{"run", "--strategy", confirmedExit}, args...)); err != nil {
			t.Fatal(err)
		}
	}
}
