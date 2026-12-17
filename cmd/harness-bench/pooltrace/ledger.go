package pooltrace

import (
	"context"
	"errors"
	"time"
)

type ledgerKey struct{}

type LedgerWrite struct {
	Operation  string       `json:"Operation"`
	StartNS    int64        `json:"StartNS"`
	BudgetNS   int64        `json:"BudgetNS"`
	DurationNS int64        `json:"DurationNS"`
	Acquires   []LedgerSpan `json:"Acquires"`
	Queries    []LedgerSpan `json:"Queries"`
	Result     string       `json:"Result"`
}

type LedgerSpan struct {
	StartNS    int64  `json:"StartNS"`
	DurationNS int64  `json:"DurationNS"`
	PID        uint32 `json:"PID"`
	Failed     bool   `json:"Failed"`
}

func TraceLedger(ctx context.Context, operation string, run func(context.Context) error) error {
	return workerHolds.traceLedger(ctx, operation, run)
}

func (t *tracker) traceLedger(ctx context.Context, operation string, run func(context.Context) error) error {
	start := time.Now()
	deadline, _ := ctx.Deadline()
	w := &LedgerWrite{Operation: operation, StartNS: start.UnixNano(), BudgetNS: deadline.Sub(start).Nanoseconds(), Result: "ok"}
	err := run(context.WithValue(ctx, ledgerKey{}, w))
	w.DurationNS = time.Since(start).Nanoseconds()
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded):
		w.Result = "deadline"
	case errors.Is(err, context.Canceled):
		w.Result = "canceled"
	default:
		w.Result = "error"
	}
	t.mu.Lock()
	t.ledger = append(t.ledger, *w)
	t.mu.Unlock()
	return err
}

type ledgerQueryKey struct{}
type ledgerQuery struct {
	write *LedgerWrite
	start time.Time
	pid   uint32
}

func (q ledgerQuery) end(err error) {
	q.write.Queries = append(q.write.Queries, LedgerSpan{StartNS: q.start.UnixNano(), DurationNS: time.Since(q.start).Nanoseconds(), PID: q.pid, Failed: err != nil})
}
