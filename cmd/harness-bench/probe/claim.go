package probe

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type claimWindow struct {
	context.Context
	ref db.HarnessTurnRef
}

func ClaimContext(ctx context.Context, msg jetstream.Msg, ref db.HarnessTurnRef) context.Context {
	if msg == nil || os.Getenv("BENCH_PAUSE_CLAIM") == "" {
		return ctx
	}
	meta, err := msg.Metadata()
	if err != nil || meta.Stream != "OMA_HARNESS_TURNS" || meta.NumDelivered != 1 {
		return ctx
	}
	return claimWindow{ctx, ref}
}

func (c claimWindow) PauseClaim(point string) {
	if os.Getenv("BENCH_PAUSE_CLAIM") != point {
		return
	}
	Send("claim-pending", db.HarnessTurnLease{Ref: c.ref}, 1)
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
	}
}

func claimFailure(err error) (string, string) {
	phase := ""
	var f *db.HarnessClaimFailure
	if errors.As(err, &f) {
		phase = f.Phase
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline", phase
	case errors.Is(err, context.Canceled):
		return "canceled", phase
	case errors.Is(err, sql.ErrTxDone):
		return "tx_done", phase
	default:
		return "other", phase
	}
}
