package pooltrace

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAcquisitionScope(t *testing.T) {
	var tracer Tracer
	before := Read()
	Trigger()
	ctx, end := Start(t.Context())
	_, endChild := Start(ctx)
	endChild()
	defer end()
	for _, parent := range []bool{false, true} {
		base := t.Context()
		if parent {
			base = ctx
		}
		timed := tracer.TraceAcquireStart(base, nil, pgxpool.TraceAcquireStartData{})
		tracer.TraceAcquireEnd(timed, nil, pgxpool.TraceAcquireEndData{})
	}
	var delta Snapshot
	delta.AddDelta(before, Read())
	if delta.Triggers != 1 || delta.Peak != 2 || delta.Starts != 2 || delta.ScanAcquires != 1 || delta.OtherAcquires != 1 {
		t.Fatal(delta)
	}
}

func TestNestedAcquirePaths(t *testing.T) {
	var tracer Tracer
	before := Read()
	work := WithPath(t.Context(), Work)
	for _, path := range []Path{Claim, Work, Commit, Resume, Settle, Renew} {
		timed := tracer.TraceAcquireStart(WithPath(work, path), nil, pgxpool.TraceAcquireStartData{})
		tracer.TraceAcquireEnd(timed, nil, pgxpool.TraceAcquireEndData{})
	}
	var d Snapshot
	d.AddDelta(before, Read())
	if d.OtherAcquires != 6 || d.ScanAcquires != 0 || d.Paths[Other].Count != 0 {
		t.Fatal(d)
	}
	for _, path := range []Path{Claim, Work, Commit, Resume, Settle, Renew} {
		if d.Paths[path].Count != 1 {
			t.Fatal(path, d)
		}
	}
}
