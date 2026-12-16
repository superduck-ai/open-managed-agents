package probe

import (
	"context"
	"os"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type releaseWindow struct {
	context.Context
	lease  db.HarnessTurnLease
	locked bool
}

func PauseBeforeWork(ctx context.Context, lease db.HarnessTurnLease) bool {
	if lease.Epoch != 1 || os.Getenv("BENCH_STRATEGY") != "release-timeout" {
		return false
	}
	Send("before-work", lease, 1)
	select {
	case <-ctx.Done():
		return true
	case <-time.After(15 * time.Second):
		return false
	}
}

func ReleaseContext(ctx context.Context, msg jetstream.Msg, lease db.HarnessTurnLease) context.Context {
	m, ok := msg.(*deliveryTrace)
	if !ok || m.blocked || lease.Epoch != 1 || os.Getenv("BENCH_STRATEGY") != "release-timeout" {
		return ctx
	}
	m.blocked = true
	return &releaseWindow{Context: ctx, lease: lease}
}

func (w *releaseWindow) ReleaseLocked() { w.locked = true }

func ReleaseResult(ctx context.Context, err error) {
	if w, ok := ctx.(*releaseWindow); ok && w.locked && err != nil && ctx.Err() == context.DeadlineExceeded {
		Send("release-timeout", w.lease, 1)
	}
}
