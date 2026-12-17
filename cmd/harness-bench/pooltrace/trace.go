package pooltrace

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var delayQueries atomic.Bool
var delayed atomic.Int64

func DelayQueries(enabled bool) { delayQueries.Store(enabled) }
func DelayedQueries() int64     { return delayed.Load() }

type Tracer struct{ holds *tracker }
type pathKey struct{}
type Path int

const (
	Other Path = iota
	Claim
	Work
	Commit
	Resume
	Turn
	Settle
	Renew
	Prepare
	Record
	Webhook
	Budget
	ReplayWait
	pathCount
)

func (p Path) String() string {
	return [pathCount]string{"other", "claim", "work", "finish_other", "resume", "turn", "settle", "renew", "finish_prepare", "finish_record", "finish_webhook", "finish_budget", "replay_wait"}[p]
}

func WithPath(ctx context.Context, p Path) context.Context {
	return context.WithValue(ctx, pathKey{}, p)
}

type Acquisition struct {
	Count int64 `json:"Count"`
	Slow  int64 `json:"Slow"`
	NS    int64 `json:"NS"`
}

type acquireKey struct{}
type counters struct{ count, slow, elapsed atomic.Int64 }

var paths [pathCount]counters
var triggers, starts, active, peak atomic.Int64

type Snapshot struct {
	Paths         [pathCount]Acquisition `json:"paths"`
	Triggers      int64                  `json:"triggers"`
	Starts        int64                  `json:"starts"`
	Peak          int64                  `json:"peak"`
	ScanAcquires  int64                  `json:"scan_acquires"`
	ScanSlow      int64                  `json:"scan_slow"`
	ScanUS        int64                  `json:"scan_us"`
	OtherAcquires int64                  `json:"other_acquires"`
	OtherSlow     int64                  `json:"other_slow"`
	OtherUS       int64                  `json:"other_us"`
}

func Trigger() { triggers.Add(1) }
func Start(ctx context.Context) (context.Context, func()) {
	starts.Add(1)
	n := active.Add(1)
	for seen := peak.Load(); seen < n && !peak.CompareAndSwap(seen, n); seen = peak.Load() {
	}
	return WithPath(ctx, Turn), func() { active.Add(-1) }
}

func Read() Snapshot {
	s := Snapshot{Triggers: triggers.Load(), Starts: starts.Load(), Peak: peak.Swap(0)}
	var otherNS int64
	for i := range paths {
		c := &paths[i]
		v := Acquisition{Count: c.count.Load(), Slow: c.slow.Load(), NS: c.elapsed.Load()}
		s.Paths[i] = v
		if Path(i) == Turn {
			s.ScanAcquires, s.ScanSlow, s.ScanUS = v.Count, v.Slow, v.NS/1000
		} else {
			s.OtherAcquires += v.Count
			s.OtherSlow += v.Slow
			otherNS += v.NS
		}
	}
	s.OtherUS = otherNS / 1000
	return s
}

func (t Tracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if t.holds != nil {
		ctx = t.holds.query(ctx, conn, data.SQL)
	}
	if w, ok := ctx.Value(ledgerKey{}).(*LedgerWrite); ok {
		ctx = context.WithValue(ctx, ledgerQueryKey{}, ledgerQuery{write: w, start: time.Now(), pid: conn.PgConn().PID()})
	}
	if delayQueries.Load() {
		select {
		case <-ctx.Done():
		case <-time.After(4 * time.Millisecond):
			delayed.Add(1)
		}
	}
	return ctx
}

func (Tracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return context.WithValue(ctx, acquireKey{}, time.Now())
}
func (t Tracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	start := ctx.Value(acquireKey{}).(time.Time)
	now := time.Now()
	elapsed := now.Sub(start)
	if s, ok := ctx.Value(stickyKey{}).(*Sticky); ok {
		s.Acquire += elapsed.Nanoseconds()
		if WireMode(stickyMode) && data.Conn != nil {
			s.Backend = data.Conn.PgConn().PID()
			s.Acquired = now.UnixNano()
			s.release = new(atomic.Int64)
			wireReleases.Store(data.Conn, s.release)
		}
	}
	if w, ok := ctx.Value(ledgerKey{}).(*LedgerWrite); ok {
		w.Acquires = append(w.Acquires, LedgerSpan{StartNS: start.UnixNano(), DurationNS: elapsed.Nanoseconds(), Failed: data.Err != nil})
	}
	path, _ := ctx.Value(pathKey{}).(Path)
	if t.holds != nil && data.Err == nil && data.Conn != nil {
		c := checkout{path: path, start: now, acquire: elapsed}
		if path == Work {
			c.operation = workOperation()
			c.setup, _ = ctx.Value(setupKey{}).(*setupTrace)
		}
		t.holds.begin(data.Conn, c)
	}
	target := &paths[path]
	target.count.Add(1)
	target.elapsed.Add(elapsed.Nanoseconds())
	if elapsed >= time.Millisecond {
		target.slow.Add(1)
	}
}

func (s *Snapshot) AddDelta(prev, v Snapshot) {
	for i, c := range v.Paths {
		a := &s.Paths[i]
		a.Count += c.Count - prev.Paths[i].Count
		a.Slow += c.Slow - prev.Paths[i].Slow
		a.NS += c.NS - prev.Paths[i].NS
	}
	s.Triggers += v.Triggers - prev.Triggers
	s.Starts += v.Starts - prev.Starts
	s.Peak = max(s.Peak, v.Peak)
	s.ScanAcquires += v.ScanAcquires - prev.ScanAcquires
	s.ScanSlow += v.ScanSlow - prev.ScanSlow
	s.ScanUS += v.ScanUS - prev.ScanUS
	s.OtherAcquires += v.OtherAcquires - prev.OtherAcquires
	s.OtherSlow += v.OtherSlow - prev.OtherSlow
	s.OtherUS += v.OtherUS - prev.OtherUS
}
