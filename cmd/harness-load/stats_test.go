package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

func TestAnalyzeCSVAndCapacity(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "sample.csv")

	lines := []string{
		"meta,2,4,3,50,200,500,quick,roll,mixed,10,95,0,2000",
		"launch,w0g0,1000000",
		"launch,w1g0,1000000",
		"window,1000000,3000000",
		"send,00000000-0000-0000-0000-000000000001,1050000,resume,false,false,0",
		"start,00000000-0000-0000-0000-000000000001,1060000,1050000,1,w0g0",
		"send,02000000-0000-0000-0000-000000000002,1070000,resume,true,true,1",
		"start,02000000-0000-0000-0000-000000000002,1072000,0,0,w0g0",
		"done,02000000-0000-0000-0000-000000000002,1125000,w0g0",
		"send,02000000-0000-0000-0000-000000000003,1080000,resume,false,false,2",
		"start,02000000-0000-0000-0000-000000000003,1085000,1080000,1,w0g0",
		"done,02000000-0000-0000-0000-000000000003,1138000,w0g0",
		"send,04000000-0000-0000-0000-000000000005,1100000,turn,false,false,4",
		"start,04000000-0000-0000-0000-000000000005,1102000,1100000,1,w0g0",
		"done,04000000-0000-0000-0000-000000000005,1155000,w0g0",
		"send,02000000-0000-0000-0000-000000000004,1126000,resume,false,false,3",
		"start,02000000-0000-0000-0000-000000000004,1128000,1126000,1,w0g0",
		"done,02000000-0000-0000-0000-000000000004,1180000,w0g0",
		"send,04000000-0000-0000-0000-000000000006,2100000,turn,false,false,5",
		"start,04000000-0000-0000-0000-000000000006,2101000,2100000,1,w1g0",
		"done,04000000-0000-0000-0000-000000000006,2155000,w1g0",
		"stop,w0g0,1210000",
		"cancel,00000000-0000-0000-0000-000000000001,1220000,w0g0",
		"exit,w0g0,1230000",
		"launch,w0g1,1235000",
		"start,00000000-0000-0000-0000-000000000001,1240000,1050000,2,w0g1",
		"done,00000000-0000-0000-0000-000000000001,1750000,w0g1",
		"send,02000000-0000-0000-0000-000000000007,2150000,resume,false,false,6",
		"start,02000000-0000-0000-0000-000000000007,2154000,2150000,1,w0g1",
		"done,02000000-0000-0000-0000-000000000007,2210000,w0g1",
	}
	if err := os.WriteFile(csvPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := AnalyzeCSV(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	if s.Measured != 7 || s.Direct != 1 || s.Eligible != 1 {
		t.Fatalf("unexpected counts measured=%d direct=%d eligible=%d", s.Measured, s.Direct, s.Eligible)
	}
	if s.Capacity.MaxWorkerPeak != 4 || s.Capacity.MaxWorkerResume != 3 {
		t.Fatalf("unexpected peak=%d resumePeak=%d", s.Capacity.MaxWorkerPeak, s.Capacity.MaxWorkerResume)
	}
	if s.Capacity.TurnAtCap != 1 {
		t.Fatalf("expected turnAtCap=1 when w0g0 held 3/3 resumes at t=1102000, got %d", s.Capacity.TurnAtCap)
	}
	if s.Capacity.OverSlotCount != 0 || s.Capacity.OverResumeCapCount != 0 {
		t.Fatalf("unexpected capacity violation: %+v", s.Capacity)
	}
	if s.RecoveryCompleted != 1 || s.ShortDirectHits != 1 {
		t.Fatalf("recoveryCompleted=%d shortDirectHits=%d", s.RecoveryCompleted, s.ShortDirectHits)
	}
	if len(s.Cancels) != 1 || s.Repeat != 0 || s.ResumeAfterCancel.P99 != 20.0 {
		t.Fatalf("unexpected cancel metrics cancels=%d repeat=%d racP99=%.2f", len(s.Cancels), s.Repeat, s.ResumeAfterCancel.P99)
	}
	if len(s.Restarts) != 1 || s.Restarts[0].Old != "w0g0" || s.Restarts[0].Cancelled != 1 {
		t.Fatalf("unexpected restarts: %+v", s.Restarts)
	}
}

func TestCheckBaselinePassesAndCatchesRegressions(t *testing.T) {
	catalog, err := loadBaselineCatalog("")
	if err != nil {
		t.Fatal(err)
	}

	healthy := RunSummary{
		Meta: RunMeta{
			Profile:    "quick",
			Mode:       "roll",
			Lane:       "mixed",
			Workers:    4,
			Slots:      64,
			ResumesCap: 51,
		},
		Util: 85.0,
		Capacity: CapacitySummary{
			TurnAtCap:          12,
			OverSlotCount:      0,
			OverResumeCapCount: 0,
		},
		Turn:              LaneRate{ZeroWindows: 0},
		Resume:            LaneRate{ZeroWindows: 0},
		TurnWaitP99Ms:     1.5,
		ShortWaitP99Ms:    220.0,
		ShortDirectHits:   12000,
		RecoveryCompleted: 300,
		Repeat:            0,
		ResumeAfterCancel: Quantiles{P99: 28.5},
	}
	if fails := CheckBaseline(healthy, catalog); len(fails) != 0 {
		t.Fatalf("expected healthy summary to pass baseline, got %v", fails)
	}

	regressions := []struct {
		name   string
		mutate func(*RunSummary)
		want   string
	}{
		{
			name:   "over slot capacity",
			mutate: func(s *RunSummary) { s.Capacity.OverSlotCount = 1 },
			want:   "over_slot_count",
		},
		{
			name:   "over resume quota",
			mutate: func(s *RunSummary) { s.Capacity.OverResumeCapCount = 1 },
			want:   "over_resume_cap_count",
		},
		{
			name:   "turn reserve unused at cap",
			mutate: func(s *RunSummary) { s.Capacity.TurnAtCap = 0 },
			want:   "turn_at_cap",
		},
		{
			name:   "turn starvation regression",
			mutate: func(s *RunSummary) { s.TurnWaitP99Ms = 800.0 },
			want:   "turn_global_wait_p99",
		},
		{
			name:   "head of line resume regression",
			mutate: func(s *RunSummary) { s.ShortWaitP99Ms = 4879.0 },
			want:   "short_global_wait_p99",
		},
		{
			name:   "recovery starvation regression",
			mutate: func(s *RunSummary) { s.RecoveryCompleted = 0 },
			want:   "recovery_completed",
		},
		{
			name:   "multi interruption regression",
			mutate: func(s *RunSummary) { s.Repeat = 2 },
			want:   "repeat_interruptions",
		},
		{
			name:   "slow handoff resume regression",
			mutate: func(s *RunSummary) { s.ResumeAfterCancel.P99 = 900.0 },
			want:   "resume_after_cancel_p99",
		},
	}

	for _, tc := range regressions {
		t.Run(tc.name, func(t *testing.T) {
			candidate := healthy
			tc.mutate(&candidate)
			fails := CheckBaseline(candidate, catalog)
			if len(fails) == 0 || !strings.Contains(strings.Join(fails, ";"), tc.want) {
				t.Fatalf("expected failure containing %q, got %v", tc.want, fails)
			}
		})
	}
}

func TestHTTPAffinityStoreRoundTrip(t *testing.T) {
	srv, err := startAffinityHTTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	store := newHTTPAffinityStore(srv.addr)
	ctx := t.Context()

	_, found, err := store.Get(ctx, "sess-1")
	if err != nil || found {
		t.Fatalf("expected cache miss, got found=%v err=%v", found, err)
	}

	want := harnessworker.AffinityEntry{WorkerID: "w1", Incarnation: "inc-2"}
	if err := store.Set(ctx, "sess-1", want); err != nil {
		t.Fatal(err)
	}
	got, found, err := store.Get(ctx, "sess-1")
	if err != nil || !found || got != want {
		t.Fatalf("got found=%v entry=%+v err=%v, want %+v", found, got, err, want)
	}

	if fmt.Sprintf("%s", got.WorkerID) != "w1" {
		t.Fatalf("unexpected worker %q", got.WorkerID)
	}
}
