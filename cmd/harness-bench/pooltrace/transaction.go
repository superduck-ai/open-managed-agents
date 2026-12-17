package pooltrace

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/superduck-ai/yourbatis"
)

type Call struct {
	Stage      string `json:"stage"`
	Method     string `json:"method"`
	OffsetNS   int64  `json:"offset_ns"`
	DurationNS int64  `json:"duration_ns"`
	Failed     bool   `json:"failed,omitempty"`
}

type Transaction struct {
	Calls []Call `json:"calls"`
}

type stageKey struct{}
type methodKey struct{}
type queryKey struct{}

type queryStart struct {
	tx   *Transaction
	call Call
	at   time.Time
}

func Stage(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, stageKey{}, name)
}

type Statements struct{ yourbatis.Executor }

func (s Statements) DatabaseID() string { return yourbatis.ExecutorDatabaseID(s.Executor) }
func (s Statements) Query(ctx context.Context, st yourbatis.Statement, b yourbatis.BoundSQL) (*sql.Rows, error) {
	return s.Executor.Query(context.WithValue(ctx, methodKey{}, st.ID), st, b)
}
func (s Statements) Exec(ctx context.Context, st yourbatis.Statement, b yourbatis.BoundSQL) (sql.Result, error) {
	return s.Executor.Exec(context.WithValue(ctx, methodKey{}, st.ID), st, b)
}

func (t *tracker) query(ctx context.Context, conn *pgx.Conn, statement string) context.Context {
	t.mu.Lock()
	c := t.active[conn]
	t.mu.Unlock()
	if c.tx == nil {
		return ctx
	}
	stage, _ := ctx.Value(stageKey{}).(string)
	method, _ := ctx.Value(methodKey{}).(string)
	switch {
	case strings.EqualFold(statement, "begin"):
		stage, method = "begin", "BEGIN"
	case strings.EqualFold(statement, "commit"):
		stage, method = "commit", "COMMIT"
	case strings.EqualFold(statement, "rollback"):
		stage, method = "rollback", "ROLLBACK"
	}
	now := time.Now()
	return context.WithValue(ctx, queryKey{}, queryStart{tx: c.tx, at: now, call: Call{Stage: stage, Method: method, OffsetNS: now.Sub(c.start).Nanoseconds()}})
}

func (Tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if l, ok := ctx.Value(ledgerQueryKey{}).(ledgerQuery); ok {
		l.end(data.Err)
	}
	q, ok := ctx.Value(queryKey{}).(queryStart)
	if !ok {
		return
	}
	q.call.DurationNS = time.Since(q.at).Nanoseconds()
	q.call.Failed = data.Err != nil
	q.tx.Calls = append(q.tx.Calls, q.call)
}
