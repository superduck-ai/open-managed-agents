package pooltrace

import (
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Hold struct {
	Operation  string       `json:"operation,omitempty"`
	Tx         *Transaction `json:"tx,omitempty"`
	Path       Path         `json:"Path"`
	StartNS    int64        `json:"StartNS"`
	AcquireNS  int64        `json:"AcquireNS"`
	DurationNS int64        `json:"DurationNS"`
}

type Batch struct {
	Ledger   []LedgerWrite `json:"ledger,omitempty"`
	Holds    []Hold        `json:"holds,omitempty"`
	OldestNS int64         `json:"oldest_ns,omitempty"`
	Unpaired int64         `json:"unpaired,omitempty"`
}

type checkout struct {
	setup     *setupTrace
	operation string
	tx        *Transaction
	path      Path
	start     time.Time
	acquire   time.Duration
}

type tracker struct {
	mu        sync.Mutex
	active    map[*pgx.Conn]checkout
	completed []Hold
	ledger    []LedgerWrite
	unpaired  int64
}

var workerHolds tracker

func NewTracer() Tracer {
	if os.Getenv("BENCH_READY_DIR") != "" {
		return Tracer{holds: &workerHolds}
	}
	return Tracer{}
}

func (t *tracker) begin(conn *pgx.Conn, c checkout) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		t.active = make(map[*pgx.Conn]checkout)
	}
	if _, ok := t.active[conn]; ok {
		t.unpaired++
	}
	if c.path == Record || c.path == Work && c.operation == "(*DB).tokenTransaction" {
		c.tx = &Transaction{}
	}
	t.active[conn] = c
}

var wireReleases sync.Map

func (t Tracer) TraceRelease(_ *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	if WireMode(stickyMode) {
		if v, ok := wireReleases.LoadAndDelete(data.Conn); ok {
			v.(*atomic.Int64).Store(time.Now().UnixNano())
		}
	}
	if t.holds != nil {
		t.holds.end(data.Conn, time.Now())
	}
}

func (t *tracker) end(conn *pgx.Conn, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.active[conn]
	if !ok {
		t.unpaired++
		return
	}
	delete(t.active, conn)
	c.setup.record(c, now.Sub(c.start))
	t.completed = append(t.completed, Hold{Operation: c.operation, Tx: c.tx, Path: c.path, StartNS: c.start.UnixNano(), AcquireNS: c.acquire.Nanoseconds(), DurationNS: now.Sub(c.start).Nanoseconds()})
}

func (t *tracker) take() Batch {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := Batch{Holds: t.completed, Unpaired: t.unpaired}
	b.Ledger, t.ledger = t.ledger, nil
	t.completed = nil
	for _, c := range t.active {
		if b.OldestNS == 0 || c.start.UnixNano() < b.OldestNS {
			b.OldestNS = c.start.UnixNano()
		}
	}
	return b
}

func ReadHolds() Batch { return workerHolds.take() }
