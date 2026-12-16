package probe

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type failingNak struct{ jetstream.Msg }

func (failingNak) Nak() error                       { return context.DeadlineExceeded }
func (failingNak) NakWithDelay(time.Duration) error { return nil }

func TestDeliveryTracePreservesNakResult(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stages")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m := &deliveryTrace{Msg: failingNak{}, base: deliveryStage{Delivery: 2, Turn: "turn"}, out: f}
	if !errors.Is(m.Nak(), context.DeadlineExceeded) {
		t.Fatal("lost nak error")
	}
	if err = m.NakWithDelay(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(f)
	for _, delay := range []int64{0, 2000} {
		var row deliveryStage
		if err := dec.Decode(&row); err != nil || row.Turn != "turn" || row.Delivery != 2 || row.Stage != "nak" || row.DelayMS != delay || (row.Failure == "deadline") != (delay == 0) {
			t.Fatal(row, err)
		}
	}
}

func TestReleaseLockOnlyOnce(t *testing.T) {
	t.Setenv("BENCH_STRATEGY", "release-timeout")
	m := &deliveryTrace{}
	ctx := t.Context()
	if ReleaseContext(ctx, m, db.HarnessTurnLease{Epoch: 2}) != ctx {
		t.Fatal("blocked successor")
	}
	lease := db.HarnessTurnLease{Epoch: 1}
	if ReleaseContext(ctx, m, lease) == ctx || ReleaseContext(ctx, m, lease) != ctx {
		t.Fatal("expected exactly one blocked release")
	}
}
