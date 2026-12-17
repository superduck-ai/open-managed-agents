package pooltrace

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCheckoutPairing(t *testing.T) {
	var h tracker
	tr := Tracer{holds: &h}
	c := new(pgx.Conn)
	ctx := tr.TraceAcquireStart(WithPath(t.Context(), Record), nil, pgxpool.TraceAcquireStartData{})
	tr.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Err: context.Canceled})
	if b := h.take(); b.OldestNS != 0 || len(b.Holds) != 0 {
		t.Fatal(b)
	}
	tr.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: c})
	if h.take().Unpaired != 1 {
		t.Fatal("unmatched release missed")
	}
	for _, path := range []Path{Webhook, Budget} {
		ctx = tr.TraceAcquireStart(WithPath(t.Context(), path), nil, pgxpool.TraceAcquireStartData{})
		tr.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: c})
		start := h.take().OldestNS
		if start == 0 {
			t.Fatal("missing checkout")
		}
		tr.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: c})
		b := h.take()
		if b.OldestNS != 0 || len(b.Holds) != 1 || b.Holds[0].StartNS != start || b.Holds[0].Path != path || len(h.take().Holds) != 0 {
			t.Fatal(b)
		}
	}
	h.begin(c, checkout{start: time.Now()})
	h.begin(c, checkout{start: time.Now()})
	if h.take().Unpaired != 2 {
		t.Fatal("duplicate checkout missed")
	}
}

func TestLedgerTrace(t *testing.T) {
	var h tracker
	tr := Tracer{holds: &h}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	err := h.traceLedger(ctx, "arm", func(c context.Context) error {
		c = tr.TraceAcquireStart(c, nil, pgxpool.TraceAcquireStartData{})
		tr.TraceAcquireEnd(c, nil, pgxpool.TraceAcquireEndData{Err: context.DeadlineExceeded})
		return context.DeadlineExceeded
	})
	batch := h.take()
	if err != context.DeadlineExceeded || len(batch.Ledger) != 1 || batch.Ledger[0].Result != "deadline" || !batch.Ledger[0].Acquires[0].Failed || len(batch.Ledger[0].Queries) != 0 {
		t.Fatal(err, batch)
	}
	err = h.traceLedger(ctx, "observe", func(c context.Context) error {
		q := ledgerQuery{write: c.Value(ledgerKey{}).(*LedgerWrite), start: time.Now(), pid: 42}
		tr.TraceQueryEnd(context.WithValue(c, ledgerQueryKey{}, q), nil, pgx.TraceQueryEndData{})
		return nil
	})
	batch = h.take()
	if err != nil || len(batch.Ledger) != 1 || batch.Ledger[0].Result != "ok" || batch.Ledger[0].Queries[0].PID != 42 || len(h.take().Ledger) != 0 {
		t.Fatal(err, batch)
	}
}
