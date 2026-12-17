package pooltrace

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"testing"
)

func TestRecordQueryScope(t *testing.T) {
	h := new(tracker)
	tr := Tracer{holds: h}
	c := new(pgx.Conn)
	for _, path := range []Path{Work, Record} {
		ctx := tr.TraceAcquireStart(WithPath(t.Context(), path), nil, pgxpool.TraceAcquireStartData{})
		tr.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Conn: c})
		for _, stmt := range []string{"begin", "private input", "commit"} {
			base := context.Background()
			if stmt == "private input" {
				base = context.WithValue(Stage(base, "events"), methodKey{}, "Mapper.Insert")
			}
			q := tr.TraceQueryStart(base, c, pgx.TraceQueryStartData{SQL: stmt})
			tr.TraceQueryEnd(q, c, pgx.TraceQueryEndData{})
		}
		tr.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: c})
		tx := h.take().Holds[0].Tx
		if path == Work && tx != nil {
			t.Fatal("non-record transaction")
		}
		if path == Record && (tx == nil || len(tx.Calls) != 3 || tx.Calls[1].Method != "Mapper.Insert" || tx.Calls[2].Stage != "commit") {
			t.Fatal(tx)
		}
	}
}
