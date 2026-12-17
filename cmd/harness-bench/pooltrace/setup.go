package pooltrace

import (
	"context"
	"runtime/metrics"
	"slices"
	"sync"
	"syscall"
	"time"
)

type SetupPoint struct {
	Name string `json:"Name"`
	AtUS int64  `json:"AtUS"`
}

type SetupDB struct {
	Stage     string `json:"Stage"`
	Operation string `json:"Operation"`
	WaitNS    int64  `json:"WaitNS"`
	HoldNS    int64  `json:"HoldNS"`
}

type Setup struct {
	CPUUS         int64        `json:"cpu_us,omitempty"`
	GCCycles      int64        `json:"gc_cycles,omitempty"`
	FirstTextUS   int64        `json:"first_text_us,omitempty"`
	RemoteRows    int          `json:"remote_rows,omitempty"`
	HistorySource string       `json:"HistorySource"`
	Points        []SetupPoint `json:"Points"`
	Database      []SetupDB    `json:"Database"`
}

type setupKey struct{}
type setupTrace struct {
	mu   sync.Mutex
	data Setup
	sent bool
}

func StartSetup(ctx context.Context) context.Context {
	return context.WithValue(ctx, setupKey{}, &setupTrace{})
}

func MarkSetup(ctx context.Context, name string) {
	t, _ := ctx.Value(setupKey{}).(*setupTrace)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sent {
		return
	}
	for i := len(t.data.Database) - 1; i >= 0 && t.data.Database[i].Stage == ""; i-- {
		t.data.Database[i].Stage = name
	}
	t.data.Points = append(t.data.Points, SetupPoint{name, time.Now().UnixMicro()})
	t.sent = name == "ledger_arm"
}

func (t *setupTrace) record(c checkout, elapsed time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.sent {
		t.data.Database = append(t.data.Database, SetupDB{"", c.operation, c.acquire.Nanoseconds(), elapsed.Nanoseconds()})
	}
}

func SnapshotSetup(ctx context.Context) *Setup {
	t, _ := ctx.Value(setupKey{}).(*setupTrace)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var usage syscall.Rusage
	var cpu int64
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		cpu = (usage.Utime.Nano() + usage.Stime.Nano()) / 1000
	}
	samples := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(samples)
	return &Setup{CPUUS: cpu, GCCycles: int64(samples[0].Value.Uint64()), FirstTextUS: t.data.FirstTextUS, RemoteRows: t.data.RemoteRows, HistorySource: t.data.HistorySource, Points: slices.Clone(t.data.Points), Database: slices.Clone(t.data.Database)}
}

func FirstText(ctx context.Context) {
	t, _ := ctx.Value(setupKey{}).(*setupTrace)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.data.FirstTextUS == 0 {
		t.data.FirstTextUS = time.Now().UnixMicro()
	}
}

func SetupHistory(ctx context.Context, source string, rows int) {
	t, _ := ctx.Value(setupKey{}).(*setupTrace)
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.sent {
		t.data.HistorySource = source
		t.data.RemoteRows = rows
	}
}
