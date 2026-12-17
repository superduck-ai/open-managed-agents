package pooltrace

import (
	"testing"
	"time"
)

func TestSetupLifetime(t *testing.T) {
	if SnapshotSetup(t.Context()) != nil {
		t.Fatal("unexpected setup without work")
	}
	ctx := StartSetup(t.Context())
	other := StartSetup(t.Context())
	var tr tracker
	c := checkout{setup: ctx.Value(setupKey{}).(*setupTrace), path: Work, operation: "catalog", acquire: time.Millisecond, start: time.Now()}
	tr.begin(nil, c)
	tr.end(nil, c.start.Add(2*time.Millisecond))
	SetupHistory(ctx, "cold", 3)
	MarkSetup(ctx, "history")
	first := SnapshotSetup(ctx)
	first.Points[0].Name = "mutated"
	MarkSetup(ctx, "ledger_arm")
	MarkSetup(ctx, "later")
	SetupHistory(ctx, "later", 0)
	tr.begin(nil, c)
	tr.end(nil, c.start.Add(time.Second))
	FirstText(ctx)
	at := SnapshotSetup(ctx).FirstTextUS
	FirstText(ctx)
	if at == 0 || SnapshotSetup(ctx).FirstTextUS != at || first.FirstTextUS != 0 || first.RemoteRows != 3 {
		t.Fatal("first text or history snapshot changed")
	}
	got := SnapshotSetup(ctx)
	if got.HistorySource != "cold" || len(got.Points) != 2 || got.Points[0].Name != "history" || len(got.Database) != 1 || got.Database[0] != (SetupDB{"history", "catalog", 1000000, 2000000}) {
		t.Fatalf("%+v", got)
	}
	if got := SnapshotSetup(other); len(got.Points)+len(got.Database) != 0 || got.HistorySource != "" {
		t.Fatal("cross-turn setup")
	}
}
