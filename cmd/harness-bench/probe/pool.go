package probe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type PoolPoint struct {
	pooltrace.Batch
	Pulse    int                `json:"pulse,omitempty"`
	Held     int                `json:"held,omitempty"`
	Delayed  int64              `json:"delayed,omitempty"`
	Trace    pooltrace.Snapshot `json:"trace"`
	At       time.Time          `json:"At"`
	Total    int32              `json:"Total"`
	Busy     int32              `json:"Busy"`
	Limit    int32              `json:"Limit"`
	Waits    int64              `json:"Waits"`
	Canceled int64              `json:"Canceled"`
	WaitNS   int64              `json:"WaitNS"`
}

func PoolPath(dir string, pid int) string {
	return filepath.Join(dir, "pool-"+strconv.Itoa(pid)+".jsonl")
}

func SamplePool(ctx context.Context, d *db.DB) {
	file, err := os.OpenFile(PoolPath(os.Getenv("BENCH_READY_DIR"), os.Getpid()), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	defer file.Close()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	enc := json.NewEncoder(file)
	pressure := pressureState{path: PressurePath(os.Getenv("BENCH_READY_DIR"), os.Getpid())}
	enabled := os.Getenv("BENCH_STORM_PRESSURE") == "1"
	defer pressure.release()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if enabled {
				pressure.tick(ctx, d.ListenerPool())
			}
			stat := d.ListenerPool().Stat()
			point := PoolPoint{Batch: pooltrace.ReadHolds(), Pulse: pressure.pulse, Held: len(pressure.held), Delayed: pooltrace.DelayedQueries(), Trace: pooltrace.Read(), At: time.Now(), Total: stat.TotalConns(), Busy: stat.AcquiredConns(), Limit: stat.MaxConns(), Waits: stat.EmptyAcquireCount(), Canceled: stat.CanceledAcquireCount(), WaitNS: stat.EmptyAcquireWaitTime().Nanoseconds()}
			if enc.Encode(point) != nil {
				return
			}
		}
	}
}
