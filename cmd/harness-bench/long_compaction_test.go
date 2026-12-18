package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseLongCompactionProfile(t *testing.T) {
	s, err := parse([]string{"run", "--profile", longCompactionProfile, "--rps", "6", "--seed", "42"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Tasks) != 1 || s.Tasks[0].Fault != longCompactionProfile || s.Rate != 6 {
		t.Fatalf("unexpected suite %+v", s)
	}
	for _, args := range [][]string{
		{"run", "--profile", longCompactionProfile, "--seed", "42"},
		{"run", "--profile", longCompactionProfile, "--rps", "6", "--strategy", "quorum"},
		{"run", "--profile", longCompactionProfile, "--rps", "6", "--case", "F01"},
		{"run", "--profile", longCompactionProfile, "--rps", "6", "--rounds", "2"},
		{"run", "--profile", longCompactionProfile, "--rps", "6", "--recovery-only"},
	} {
		if _, err := parse(args); err == nil {
			t.Errorf("accepted invalid args %v", args)
		}
	}
}

func TestParseLongCompactRequest(t *testing.T) {
	p := longCompactTask("abc123", longCompactionProfile, 6)

	pre := []message{
		textMessage("user", p.Inputs[0]),
		textMessage("assistant", p.Expected[0]),
		textMessage("user", p.Inputs[1]),
	}
	got, err := parseLongCompactRequest(p.ID, pre)
	if err != nil || got.hasSummary || got.summaryUpTo != 0 || len(got.indices) != 3 {
		t.Fatalf("pre-compaction parse failed: got=%+v err=%v", got, err)
	}

	midCut := []message{
		textMessage("user", fmt.Sprintf("LC-SUM-%s-R1-PREV-0-UPTO-3", p.ID)),
		textMessage("user", "runtime context injected reminder"),
		textMessage("assistant", p.Expected[1]),
		textMessage("user", p.Inputs[2]),
	}
	got, err = parseLongCompactRequest(p.ID, midCut)
	if err != nil || !got.hasSummary || got.summaryRound != 1 || got.summaryUpTo != 3 || len(got.indices) != 2 {
		t.Fatalf("mid-turn cut parse failed: got=%+v err=%v", got, err)
	}

	fullCut := []message{
		textMessage("user", fmt.Sprintf("LC-SUM-%s-R2-PREV-1-UPTO-6", p.ID)),
		textMessage("user", p.Inputs[3]),
		textMessage("assistant", p.Expected[3]),
		textMessage("user", p.Inputs[4]),
	}
	got, err = parseLongCompactRequest(p.ID, fullCut)
	if err != nil || got.summaryRound != 2 || got.summaryUpTo != 6 || len(got.indices) != 3 {
		t.Fatalf("full-turn cut parse failed: got=%+v err=%v", got, err)
	}

	coalescedRaw, _ := json.Marshal([]block{
		{Type: "text", Text: fmt.Sprintf("<compacted-summary>\nLC-SUM-%s-R2-PREV-1-UPTO-8\n</compacted-summary>", p.ID)},
		{Type: "text", Text: p.Inputs[4]},
	})
	got, err = parseLongCompactRequest(p.ID, []message{{Role: "user", Content: coalescedRaw}})
	if err != nil || !got.hasSummary || got.summaryRound != 2 || got.summaryUpTo != 8 || len(got.indices) != 1 || got.indices[0] != 9 {
		t.Fatalf("coalesced multi-block parse failed: got=%+v err=%v", got, err)
	}

	for name, bad := range map[string][]message{
		"stale-after-summary": {
			textMessage("user", fmt.Sprintf("LC-SUM-%s-R1-PREV-0-UPTO-4", p.ID)),
			textMessage("user", p.Inputs[1]),
		},
		"gap": {
			textMessage("user", p.Inputs[0]),
			textMessage("user", p.Inputs[1]),
		},
		"duplicate-turn": {
			textMessage("user", p.Inputs[0]),
			textMessage("assistant", p.Expected[0]),
			textMessage("assistant", p.Expected[0]),
		},
		"two-summaries": {
			textMessage("user", fmt.Sprintf("LC-SUM-%s-R1-PREV-0-UPTO-2", p.ID)),
			textMessage("user", fmt.Sprintf("LC-SUM-%s-R2-PREV-1-UPTO-4", p.ID)),
			textMessage("user", p.Inputs[2]),
		},
		"broken-chain": {
			textMessage("user", fmt.Sprintf("LC-SUM-%s-R3-PREV-1-UPTO-6", p.ID)),
			textMessage("user", p.Inputs[3]),
		},
		"wrong-role": {
			textMessage("assistant", p.Inputs[0]),
		},
	} {
		if _, err := parseLongCompactRequest(p.ID, bad); err == nil {
			t.Errorf("%s accepted invalid request", name)
		}
	}
}

func validLongCompactProofSample() *longCompactProof {
	return &longCompactProof{
		TurnsCompleted:               longCompactTurns,
		Compactions:                  11,
		ProactiveCompactions:         10,
		ReactiveCompactions:          1,
		SummaryRequests:              12,
		MaxMessagesToLLM:             19,
		ColdSwitchWorker:             "w2",
		ColdSwitchDone:               true,
		StaleL1SyncDelta:             1,
		StaleL2FileExisted:           true,
		StaleL2SyncDelta:             1,
		MidCompactDeadPID:            1001,
		MidCompactNewPID:             1002,
		MidCompactEpoch:              2,
		MidCompactTakeoverMS:         28500,
		PostCommitDeadPID:            1002,
		PostCommitNewPID:             1003,
		PostCommitEpoch:              2,
		PostCommitTakeoverMS:         29100,
		PostCommitDuplicateSummaries: 0,
		GracefulOldPID:               1004,
		GracefulNewPID:               1003,
		GracefulTakeoverMS:           10400,
		DistinctWorkers:              3,
		SessionEventPages:            2,
		ThreadEventPages:             2,
		SSEReplayVerified:            true,
		CompanionVerified:            longCompactCompanionCount,
		CompanionCompactions:         []int{3, 3},
		DuringCanaryMS:               180,
		AfterCanaryMS:                175,
		LoadRate:                     6,
		LoadTotal:                    6 * longCompactLoadSeconds,
		LoadVerified:                 6 * longCompactLoadSeconds,
		LoadMissed:                   0,
	}
}

func TestLongCompactProofValidationAndReport(t *testing.T) {
	p := validLongCompactProofSample()
	if !p.valid() {
		t.Fatal("expected valid proof")
	}
	for name, mutate := range map[string]func(*longCompactProof){
		"short-turns":     func(x *longCompactProof) { x.TurnsCompleted = 59 },
		"few-compactions": func(x *longCompactProof) { x.Compactions = 8; x.ProactiveCompactions = 7; x.SummaryRequests = 9 },
		"dup-post-commit": func(x *longCompactProof) { x.PostCommitDuplicateSummaries = 1 },
		"no-l1-sync":      func(x *longCompactProof) { x.StaleL1SyncDelta = 0 },
		"no-l2-file":      func(x *longCompactProof) { x.StaleL2FileExisted = false },
		"no-l2-sync":      func(x *longCompactProof) { x.StaleL2SyncDelta = 0 },
		"single-worker":   func(x *longCompactProof) { x.DistinctWorkers = 1 },
		"no-sse":          func(x *longCompactProof) { x.SSEReplayVerified = false },
		"bad-companion":   func(x *longCompactProof) { x.CompanionCompactions = []int{3, 1} },
		"missed-load":     func(x *longCompactProof) { x.LoadVerified--; x.LoadMissed++ },
	} {
		clone := validLongCompactProofSample()
		mutate(clone)
		if clone.valid() {
			t.Errorf("%s unexpectedly valid", name)
		}
	}

	s := &suite{
		Profile:  longCompactionProfile,
		Strategy: "production",
		Tasks:    []plan{{ID: "lc01", Fault: longCompactionProfile, Turns: 1}},
		Results:  []outcome{{ID: "lc01", Fault: longCompactionProfile, LongCompaction: p, CanaryMS: []int64{180, 175}, Hit: true}},
		Rate:     6,
	}
	if err := s.checkLongCompaction(); err != nil {
		t.Fatalf("checkLongCompaction: %v", err)
	}
	report := s.longCompactionReport()
	for _, want := range []string{"turns=60", "compactions=11", "stale_L1_syncs=+1", "stale_L2_syncs=+1", "dup=0", "sse_replay=true"} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q: %s", want, report)
		}
	}
}
