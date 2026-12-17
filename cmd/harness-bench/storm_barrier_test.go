package main

import (
	"testing"
	"time"
)

func TestStormBarrierTiming(t *testing.T) {
	start := time.Unix(100, 0)
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	r := &stormTurn{trial: newTrial(task("ab", stormProfile, 1)), sent: start, partial: at(10), unblocked: at(90)}
	for _, p := range []stormBarrier{
		{}, {SnapshotPhase: snapshotInBarrier, Start: at(9), End: at(80)}, {SnapshotPhase: snapshotInBarrier, Start: at(80), End: at(79)}, {SnapshotPhase: snapshotInBarrier, Start: at(20), End: at(91)},
	} {
		if p.record(r, at(100)) == nil || len(p.Rows) != 0 {
			t.Fatal("accepted inconsistent snapshot")
		}
	}
	p := stormBarrier{SnapshotPhase: snapshotInBarrier, Start: at(20), End: at(80)}
	if p.record(r, at(89)) == nil {
		t.Fatal("accepted ACK before release")
	}
	if err := p.record(r, at(100)); err != nil {
		t.Fatal(err)
	}
	r.partial = at(19)
	if err := p.record(r, at(99)); err != nil {
		t.Fatal(err)
	}
	p.summarize()
	if p.SnapshotUS != 60000 || p.Rows[0].WaitUS != 80000 || p.Rows[0].AfterUS != 10000 || p.ExcludingWait.P99MS != 28 || p.ExcludingWait.Count != 2 || p.Rows[0].TotalUS != 100000 {
		t.Fatalf("unexpected timing %+v", p)
	}
}

func TestStormSnapshotAfterAck(t *testing.T) {
	start := time.Unix(100, 0)
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	r := &stormTurn{trial: newTrial(task("ab", stormProfile, 1)), sent: start, partial: at(10), unblocked: at(20)}
	for _, p := range []stormBarrier{
		{SnapshotPhase: snapshotAfterAck, Start: at(29), End: at(90)},
		{SnapshotPhase: snapshotAfterAck, Start: at(31), End: at(30)},
		{SnapshotPhase: "invalid", Start: at(31), End: at(90)},
	} {
		if p.record(r, at(30)) == nil || len(p.Rows) != 0 {
			t.Fatal("invalid post-ACK snapshot")
		}
	}
	p := stormBarrier{SnapshotPhase: snapshotAfterAck, Start: at(30), End: at(130)}
	if err := p.record(r, at(30)); err != nil {
		t.Fatal(err)
	}
	if p.record(r, at(31)) == nil {
		t.Fatal("snapshot started before last ACK")
	}
	p.summarize()
	if p.SnapshotUS != 100000 || p.ExcludingWait.P99MS != 20 || p.Rows[0].TotalUS != 30000 || p.Rows[0].WaitUS != 10000 {
		t.Fatalf("unexpected timing %+v", p)
	}
}

func TestStormSnapshotOption(t *testing.T) {
	for _, profile := range []string{"smoke", stormLoadProfile} {
		if _, err := parse([]string{"run", "--profile", profile, "--storm-snapshot-in-barrier"}); err == nil {
			t.Fatal("unexpected snapshot control")
		}
	}
	for _, control := range []bool{false, true} {
		args := []string{"run", "--profile", stormProfile, "--strategy", quotaLoss}
		if control {
			args = append(args, "--storm-snapshot-in-barrier")
		}
		s, err := parse(args)
		if err != nil || s.StormSnapshotInBarrier != control {
			t.Fatalf("control=%t err=%v", control, err)
		}
	}
}
