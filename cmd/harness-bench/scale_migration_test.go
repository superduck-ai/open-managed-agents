package main

import (
	"testing"
	"time"
)

func TestScaleMigrationPlanAndAudit(t *testing.T) {
	for _, bad := range [][]string{
		{"--rps", "25", "--strategy", "scale-migration", "--sessions", "22", "--rounds", "12"},
		{"--rps", "25", "--strategy", "scale-migration", "--sessions", "25", "--rounds", "12"},
		{"--rps", "25", "--strategy", "scale-migration", "--sessions", "24", "--rounds", "9"},
	} {
		if _, err := parse(append([]string{"run", "--profile", "locality"}, bad...)); err == nil {
			t.Fatalf("expected error for invalid args %v", bad)
		}
	}

	s, err := parse([]string{"run", "--profile", "locality", "--strategy", "scale-migration", "--sessions", "24", "--rps", "25", "--rounds", "12", "--seed", "42"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tasks) != 24 {
		t.Fatalf("got %d tasks, want 24", len(s.Tasks))
	}
	for i := range 12 {
		if s.Tasks[i].Turns != 12 {
			t.Fatalf("cohort A task %d turns = %d, want 12", i, s.Tasks[i].Turns)
		}
	}
	for i := 12; i < 24; i++ {
		if s.Tasks[i].Turns != 9 {
			t.Fatalf("cohort B task %d turns = %d, want 9", i, s.Tasks[i].Turns)
		}
	}

	now := time.Now()
	const sessions = 24
	const rounds = 12
	rows := make([]localityRow, sessions*rounds)
	for i := range sessions {
		start := 0
		if i >= 12 {
			start = 3
		}
		for j := start; j < rounds; j++ {
			row := localityRow{
				Round:        j + 1,
				PID:          101 + (i % 3),
				CPUUS:        int64(100 + j*10),
				GCCycles:     1,
				Claims:       1,
				Route:        "direct",
				Source:       "l1_memory/exact_hit",
				HistoryReads: 0,
				End:          now,
				TTFTUS:       500,
			}
			if i == 15 && j == 7 {
				row.Claims = 2
			}
			rows[j*sessions+i] = row
		}
	}
	rep := &scaleMigrationReport{ExpectedRows: 12*12 + 12*9}
	loc := localityReport{
		Sessions: sessions,
		Rounds:   rounds,
		Scale:    rep,
		Sources:  map[string]int{},
	}
	execRows := compactLocalityRows(rows)
	if err := loc.summarize(execRows); err != nil {
		t.Fatal(err)
	}
	scaled := map[int]bool{3: true, 15: true}
	live := map[int]string{101: "w1", 102: "w2", 103: "w3"}
	if err := auditScaleMigration(rep, rows, sessions, rounds, scaled, live); err != nil {
		t.Fatal(err)
	}
	if rep.KilledRecoveries != 1 || rep.PostScaleInDirect != 4 || rep.PostScaleInL1 != 4 {
		t.Fatalf("unexpected audit counts: %+v", rep)
	}
}
