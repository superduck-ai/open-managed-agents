package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type shutdownMessage struct {
	jetstream.Msg
	immediate int
	delays    []time.Duration
	failure   error
}

func (m *shutdownMessage) Nak() error { m.immediate++; return m.failure }
func (m *shutdownMessage) NakWithDelay(d time.Duration) error {
	m.delays = append(m.delays, d)
	return m.failure
}

func TestShutdownHandoffRejectsUnrelatedFailures(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	deadline, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	normal := workResult{serving: true, runErr: context.Canceled}
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		result workResult
		claim  db.HarnessTurnClaim
	}{
		{"live", t.Context(), normal, db.HarnessTurnClaim{}},
		{"deadline", deadline, normal, db.HarnessTurnClaim{}},
		{"once", ctx, workResult{runErr: context.Canceled}, db.HarnessTurnClaim{}},
		{"control", ctx, workResult{serving: true, runErr: context.Canceled, controlled: true}, db.HarnessTurnClaim{}},
		{"heartbeat", ctx, workResult{serving: true, runErr: context.Canceled, heartbeatErr: errors.New("lost heartbeat")}, db.HarnessTurnClaim{}},
		{"business", ctx, workResult{serving: true, runErr: errors.Join(context.Canceled, errors.New("model failed"))}, db.HarnessTurnClaim{}},
		{"deferred", ctx, workResult{serving: true, runErr: &llmretry.DeferredRetryError{Delay: time.Minute, Cause: context.Canceled}}, db.HarnessTurnClaim{}},
		{"resumed retry", ctx, normal, db.HarnessTurnClaim{LLMRetry: &db.HarnessLLMRetryState{}}},
		{"tool", ctx, normal, db.HarnessTurnClaim{Task: db.HarnessTask{Kind: db.HarnessToolTask}}},
		{"compaction", ctx, normal, db.HarnessTurnClaim{Task: db.HarnessTask{Kind: db.HarnessCompactionTask}}},
	} {
		if tc.result.shutdownModel(tc.ctx, tc.claim) {
			t.Errorf("accepted %s", tc.name)
		}
	}
}

func TestShutdownNakFailureDoesNotDoubleSend(t *testing.T) {
	m := &shutdownMessage{failure: errors.New("nak failed")}
	err := handoffModel(m, context.Canceled)
	if !errors.Is(err, m.failure) || !errors.Is(err, errNeedsRedelivery) || !errors.Is(err, context.Canceled) || m.immediate != 1 || len(m.delays) != 0 {
		t.Fatal(err, m)
	}
}

func TestShutdownHandoffOnSignal(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	signal := errors.New("terminated")
	stop(signal)
	for _, cause := range []error{signal, context.Canceled} {
		r := workResult{serving: true, runErr: fmt.Errorf("stream: %w", errors.Join(cause, nil))}
		if !r.shutdownModel(ctx, db.HarnessTurnClaim{Task: db.HarnessTask{Kind: db.HarnessModelTask}}) {
			t.Fatal(cause)
		}
	}
}

func TestShutdownCanceledClaim(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	stop()
	input := deliveryEnvelope{Kind: userInputKind, Turn: db.HarnessTurnRef{UUID: "turn"}}
	work := input.claim()
	shutdownClaim := func(ctx context.Context, serving bool, input deliveryEnvelope, work db.HarnessTurnDelivery, err error) bool {
		retry, checkErr := (&Worker{}).shutdownClaim(ctx, serving, input, work, db.HarnessTurnClaim{}, "", err)
		if checkErr != nil {
			t.Fatal(checkErr)
		}
		return retry
	}
	canceled := func(phase string, cause error) error { return &db.HarnessClaimFailure{Phase: phase, Cause: cause} }
	good := canceled("transaction", fmt.Errorf("query: %w", context.Canceled))
	for _, err := range []error{nil, context.Canceled, canceled("commit", context.Canceled), canceled("", context.Canceled), canceled("transaction", context.DeadlineExceeded), canceled("transaction", errors.Join(context.Canceled, errors.New("rollback failed"))), canceled("transaction", db.ErrWorkerEpochMismatch)} {
		if shutdownClaim(ctx, true, input, work, err) {
			t.Fatalf("unsafe %v", err)
		}
	}
	if shutdownClaim(t.Context(), true, input, work, good) || shutdownClaim(ctx, false, input, work, good) {
		t.Fatal("not shutting down")
	}
	for _, other := range []db.HarnessTurnDelivery{{Kind: db.HarnessToolTask}, {TaskUUID: "next"}, {ToolUUID: "tool"}, {InputUUID: "other"}} {
		if shutdownClaim(ctx, true, input, other, good) {
			t.Fatal(other)
		}
	}
	for _, phase := range []string{"lookup", "begin", "transaction"} {
		if !shutdownClaim(ctx, true, input, work, canceled(phase, context.Canceled)) {
			t.Fatal(phase)
		}
	}
}

func TestShutdownReleaseRetryRequiresSettlementDeadline(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for _, err := range []error{nil, context.Canceled, db.ErrWorkerEpochMismatch, errors.Join(context.DeadlineExceeded, db.ErrWorkerEpochMismatch), errors.New("release failed")} {
		if retryShutdownRelease(expired, err) {
			t.Fatalf("unsafe retry: %v", err)
		}
	}
	if retryShutdownRelease(t.Context(), context.DeadlineExceeded) {
		t.Fatal("retried before settlement deadline")
	}
	if !retryShutdownRelease(expired, fmt.Errorf("release: %w", context.DeadlineExceeded)) {
		t.Fatal("missed timed out release")
	}
}
