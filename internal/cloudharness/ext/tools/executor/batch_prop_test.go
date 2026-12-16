package executor

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
)

type batchEvent struct {
	idx   int
	isEnd bool
}

type propRunner struct {
	pool           harness.ToolPool
	activeTotal    atomic.Int32
	activeParallel atomic.Int32
	maxSeen        atomic.Int32
	barrierOverlap atomic.Bool

	mu         sync.Mutex
	events     []batchEvent
	isSafe     map[harness.ToolCallID]bool
	callIndex  map[harness.ToolCallID]int
	pairA      int
	pairB      int
	pairAReady chan struct{}
	pairBReady chan struct{}
}

func (r *propRunner) Pool() harness.ToolPool {
	return r.pool
}

func (r *propRunner) Run(_ context.Context, exec harness.ToolExecution) (tools.DispatchResult, error) {
	safe := r.isSafe[exec.Call.ID]
	idx := r.callIndex[exec.Call.ID]

	total := r.activeTotal.Add(1)
	if safe {
		par := r.activeParallel.Add(1)
		for {
			prev := r.maxSeen.Load()
			if par <= prev || r.maxSeen.CompareAndSwap(prev, par) {
				break
			}
		}
	}
	if !safe && total != 1 {
		r.barrierOverlap.Store(true)
	}

	r.mu.Lock()
	r.events = append(r.events, batchEvent{idx: idx, isEnd: false})
	r.mu.Unlock()

	if r.pairAReady != nil && r.pairBReady != nil {
		if idx == r.pairA {
			close(r.pairAReady)
			select {
			case <-r.pairBReady:
			case <-time.After(20 * time.Millisecond):
			}
		} else if idx == r.pairB {
			close(r.pairBReady)
			select {
			case <-r.pairAReady:
			case <-time.After(20 * time.Millisecond):
			}
		}
	}

	if !safe && r.activeTotal.Load() != 1 {
		r.barrierOverlap.Store(true)
	}

	r.mu.Lock()
	r.events = append(r.events, batchEvent{idx: idx, isEnd: true})
	r.mu.Unlock()

	if safe {
		r.activeParallel.Add(-1)
	}
	r.activeTotal.Add(-1)

	return tools.ImmediateResult(harness.ToolResult{
		CallID: exec.Call.ID,
		Text:   fmt.Sprintf("ok-%d", idx),
	}), nil
}

func TestPropExecuteBatchConcurrencyAndBarriers(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		maxParallel := rapid.IntRange(1, 4).Draw(t, "max_parallel")
		n := rapid.IntRange(1, 14).Draw(t, "calls_len")

		isSafe := make(map[harness.ToolCallID]bool, n)
		callIndex := make(map[harness.ToolCallID]int, n)
		calls := make([]harness.ToolCall, n)
		barrierIndices := make([]int, 0)

		for i := range n {
			safe := rapid.Bool().Draw(t, "safe")
			name := "exclusive_tool"
			if safe {
				name = "parallel_tool"
			} else {
				barrierIndices = append(barrierIndices, i)
			}
			id := harness.ToolCallID(fmt.Sprintf("call-%d", i))
			isSafe[id] = safe
			callIndex[id] = i
			calls[i] = harness.ToolCall{
				ID:        id,
				Name:      name,
				Arguments: "{}",
			}
		}

		pairA, pairB := -1, -1
		if maxParallel >= 2 {
			for i := 0; i+1 < n; i++ {
				if isSafe[calls[i].ID] && isSafe[calls[i+1].ID] {
					pairA, pairB = i, i+1
					break
				}
			}
		}

		runner := &propRunner{
			pool:      harness.ToolPoolBuiltin,
			isSafe:    isSafe,
			callIndex: callIndex,
			pairA:     pairA,
			pairB:     pairB,
		}
		if pairA != -1 {
			runner.pairAReady = make(chan struct{})
			runner.pairBReady = make(chan struct{})
		}
		exec, err := New(Config{
			Runners:          []tools.PoolRunner{runner},
			MaxParallelCalls: maxParallel,
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}

		step, err := harness.NewToolStep([]harness.ToolDefinition{
			{
				Name:              "parallel_tool",
				Pool:              harness.ToolPoolBuiltin,
				IsConcurrencySafe: func(string) bool { return true },
			},
			{
				Name:              "exclusive_tool",
				Pool:              harness.ToolPoolBuiltin,
				IsConcurrencySafe: func(string) bool { return false },
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewToolStep failed: %v", err)
		}

		outcomes, err := exec.ExecuteBatch(context.Background(), step, "t-1", calls)
		if err != nil {
			t.Fatalf("ExecuteBatch failed: %v", err)
		}
		if len(outcomes) != n {
			t.Fatalf("len(outcomes)=%d, want %d", len(outcomes), n)
		}
		if runner.barrierOverlap.Load() {
			t.Fatalf("exclusive barrier tool overlapped with another tool")
		}
		if int(runner.maxSeen.Load()) > maxParallel {
			t.Fatalf("parallel concurrency %d exceeded MaxParallelCalls %d", runner.maxSeen.Load(), maxParallel)
		}
		if pairA != -1 && runner.maxSeen.Load() < 2 {
			t.Fatalf("consecutive concurrency-safe calls (%d, %d) did not execute in parallel (maxSeen=%d, maxParallel=%d)",
				pairA, pairB, runner.maxSeen.Load(), maxParallel)
		}
		for i, outcome := range outcomes {
			if outcome.Kind != tools.DispatchImmediate {
				t.Fatalf("outcome[%d].Kind=%v, want DispatchImmediate", i, outcome.Kind)
			}
			if outcome.Outcome.Result.CallID != calls[i].ID {
				t.Fatalf("outcome[%d].CallID=%q, want %q", i, outcome.Outcome.Result.CallID, calls[i].ID)
			}
		}

		startPos := make(map[int]int, n)
		endPos := make(map[int]int, n)
		for pos, ev := range runner.events {
			if ev.isEnd {
				endPos[ev.idx] = pos
			} else {
				startPos[ev.idx] = pos
			}
		}
		if len(runner.events) != 2*n {
			t.Fatalf("expected %d lifecycle events, got %d", 2*n, len(runner.events))
		}
		for _, b := range barrierIndices {
			if endPos[b] != startPos[b]+1 {
				t.Fatalf("barrier %d was interleaved by another event: start=%d end=%d events=%+v", b, startPos[b], endPos[b], runner.events)
			}
			for prev := 0; prev < b; prev++ {
				if endPos[prev] > startPos[b] {
					t.Fatalf("call %d ended after barrier %d started", prev, b)
				}
			}
			for next := b + 1; next < n; next++ {
				if startPos[next] < endPos[b] {
					t.Fatalf("call %d started before barrier %d ended", next, b)
				}
			}
		}
	})
}

type cancelAtIndexRunner struct {
	pool        harness.ToolPool
	cancelIndex int
	cancel      context.CancelFunc
	callIndex   map[harness.ToolCallID]int
	executed    sync.Map
}

func (r *cancelAtIndexRunner) Pool() harness.ToolPool {
	return r.pool
}

func (r *cancelAtIndexRunner) Run(_ context.Context, exec harness.ToolExecution) (tools.DispatchResult, error) {
	idx := r.callIndex[exec.Call.ID]
	r.executed.Store(idx, true)
	if idx == r.cancelIndex {
		r.cancel()
	}
	return tools.ImmediateResult(harness.ToolResult{
		CallID: exec.Call.ID,
		Text:   fmt.Sprintf("ran-%d", idx),
	}), nil
}

func TestPropExecuteBatchContextCancelAbortsUnstarted(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(2, 10).Draw(t, "calls_len")
		cancelBeforeStart := rapid.Bool().Draw(t, "cancel_before_start")
		cancelIdx := rapid.IntRange(0, n-2).Draw(t, "cancel_idx")
		maxParallel := rapid.IntRange(1, 3).Draw(t, "max_parallel")

		callIndex := make(map[harness.ToolCallID]int, n)
		calls := make([]harness.ToolCall, n)
		for i := range n {
			safe := rapid.Bool().Draw(t, "safe")
			if !cancelBeforeStart && i == cancelIdx {
				safe = false
			}
			name := "exclusive_tool"
			if safe {
				name = "parallel_tool"
			}
			id := harness.ToolCallID(fmt.Sprintf("call-%d", i))
			callIndex[id] = i
			calls[i] = harness.ToolCall{
				ID:        id,
				Name:      name,
				Arguments: "{}",
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if cancelBeforeStart {
			cancel()
		}

		runner := &cancelAtIndexRunner{
			pool:        harness.ToolPoolBuiltin,
			cancelIndex: cancelIdx,
			cancel:      cancel,
			callIndex:   callIndex,
		}
		exec, err := New(Config{
			Runners:          []tools.PoolRunner{runner},
			MaxParallelCalls: maxParallel,
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		step, err := harness.NewToolStep([]harness.ToolDefinition{
			{
				Name:              "parallel_tool",
				Pool:              harness.ToolPoolBuiltin,
				IsConcurrencySafe: func(string) bool { return true },
			},
			{
				Name:              "exclusive_tool",
				Pool:              harness.ToolPoolBuiltin,
				IsConcurrencySafe: func(string) bool { return false },
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewToolStep failed: %v", err)
		}

		outcomes, err := exec.ExecuteBatch(ctx, step, "t-1", calls)
		if err != nil {
			t.Fatalf("ExecuteBatch with cancel failed: %v", err)
		}
		if len(outcomes) != n {
			t.Fatalf("len(outcomes)=%d, want %d", len(outcomes), n)
		}
		for i, outcome := range outcomes {
			if outcome.Kind != tools.DispatchImmediate {
				t.Fatalf("outcome[%d].Kind=%v, want DispatchImmediate", i, outcome.Kind)
			}
			if outcome.Outcome.Result.CallID != calls[i].ID {
				t.Fatalf("outcome[%d].CallID=%q, want %q", i, outcome.Outcome.Result.CallID, calls[i].ID)
			}
			_, ran := runner.executed.Load(i)
			mustAbort := cancelBeforeStart || i > cancelIdx
			if mustAbort && ran {
				t.Fatalf("call %d executed despite ctx already cancelled (cancelBeforeStart=%v, cancelIdx=%d)", i, cancelBeforeStart, cancelIdx)
			}
			if mustAbort || !ran {
				if !outcome.Outcome.Result.Failed || outcome.Outcome.Result.Text != harness.ToolAbortedBeforeDispatchText {
					t.Fatalf("aborted call %d expected ToolAbortedBeforeDispatchText failure, got %+v", i, outcome.Outcome.Result)
				}
			}
		}
	})
}

type blockingParallelCancelRunner struct {
	pool        harness.ToolPool
	maxParallel int
	callIndex   map[harness.ToolCallID]int
	started     atomic.Int32
	timedOut    atomic.Bool
	allFilled   chan struct{}
	release     chan struct{}
	cancel      context.CancelFunc
	executed    sync.Map
	fillOnce    sync.Once
}

func (r *blockingParallelCancelRunner) Pool() harness.ToolPool {
	return r.pool
}

func (r *blockingParallelCancelRunner) Run(_ context.Context, exec harness.ToolExecution) (tools.DispatchResult, error) {
	idx := r.callIndex[exec.Call.ID]
	r.executed.Store(idx, true)
	if int(r.started.Add(1)) >= r.maxParallel {
		r.fillOnce.Do(func() {
			r.cancel()
			close(r.allFilled)
		})
	}
	select {
	case <-r.release:
	case <-time.After(2 * time.Second):
		r.timedOut.Store(true)
	}
	return tools.ImmediateResult(harness.ToolResult{
		CallID: exec.Call.ID,
		Text:   fmt.Sprintf("ran-%d", idx),
	}), nil
}

func TestPropExecuteBatchParallelGroupCancel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		maxParallel := rapid.IntRange(1, 3).Draw(t, "max_parallel")
		queuedBehind := rapid.IntRange(1, 5).Draw(t, "queued_behind")
		n := maxParallel + queuedBehind

		callIndex := make(map[harness.ToolCallID]int, n)
		calls := make([]harness.ToolCall, n)
		for i := range n {
			id := harness.ToolCallID(fmt.Sprintf("pcall-%d", i))
			callIndex[id] = i
			calls[i] = harness.ToolCall{
				ID:        id,
				Name:      "parallel_tool",
				Arguments: "{}",
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		runner := &blockingParallelCancelRunner{
			pool:        harness.ToolPoolBuiltin,
			maxParallel: maxParallel,
			callIndex:   callIndex,
			allFilled:   make(chan struct{}),
			release:     make(chan struct{}),
			cancel:      cancel,
		}
		exec, err := New(Config{
			Runners:          []tools.PoolRunner{runner},
			MaxParallelCalls: maxParallel,
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		step, err := harness.NewToolStep([]harness.ToolDefinition{
			{
				Name:              "parallel_tool",
				Pool:              harness.ToolPoolBuiltin,
				IsConcurrencySafe: func(string) bool { return true },
			},
		}, nil)
		if err != nil {
			t.Fatalf("NewToolStep failed: %v", err)
		}

		doneReleaser := make(chan struct{})
		go func() {
			defer close(doneReleaser)
			select {
			case <-runner.allFilled:
			case <-time.After(2 * time.Second):
				runner.timedOut.Store(true)
			}
			close(runner.release)
		}()

		outcomes, err := exec.ExecuteBatch(ctx, step, "t-1", calls)
		<-doneReleaser
		if err != nil {
			t.Fatalf("ExecuteBatch failed: %v", err)
		}
		if runner.timedOut.Load() {
			t.Fatalf("parallel cancel test timed out waiting to fill semaphore: started=%d, maxParallel=%d", runner.started.Load(), maxParallel)
		}
		if len(outcomes) != n {
			t.Fatalf("len(outcomes)=%d, want %d", len(outcomes), n)
		}
		for i := maxParallel; i < n; i++ {
			if _, ran := runner.executed.Load(i); ran {
				t.Fatalf("queued parallel call %d executed despite ctx cancelled while semaphore was full", i)
			}
			if !outcomes[i].Outcome.Result.Failed || outcomes[i].Outcome.Result.Text != harness.ToolAbortedBeforeDispatchText {
				t.Fatalf("queued parallel call %d expected aborted outcome, got %+v", i, outcomes[i].Outcome.Result)
			}
		}
	})
}

func TestAcquireParallelSlotDeterministicMatrix(t *testing.T) {
	t.Run("cancelled_with_free_slot", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sem := make(chan struct{}, 1)
		for i := range 200 {
			if acquireParallelSlot(ctx, sem) {
				t.Fatalf("iter %d: acquired slot despite cancelled ctx", i)
			}
			if len(sem) != 0 {
				t.Fatalf("iter %d: leaked semaphore token (len=%d)", i, len(sem))
			}
		}
	})

	t.Run("cancelled_with_full_slot", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sem := make(chan struct{}, 1)
		sem <- struct{}{}
		if acquireParallelSlot(ctx, sem) {
			t.Fatalf("acquired slot despite cancelled ctx and full sem")
		}
		if len(sem) != 1 {
			t.Fatalf("unexpected sem len=%d, want 1", len(sem))
		}
	})

	t.Run("active_with_free_slot", func(t *testing.T) {
		sem := make(chan struct{}, 1)
		if !acquireParallelSlot(context.Background(), sem) {
			t.Fatalf("failed to acquire free slot with active ctx")
		}
		if len(sem) != 1 {
			t.Fatalf("expected sem len=1 after acquire, got %d", len(sem))
		}
		<-sem
	})

	t.Run("cancelled_while_waiting_then_released", func(t *testing.T) {
		for i := range 200 {
			ctx, cancel := context.WithCancel(context.Background())
			sem := make(chan struct{}, 1)
			sem <- struct{}{}
			resCh := make(chan bool, 1)
			go func() {
				resCh <- acquireParallelSlot(ctx, sem)
			}()
			cancel()
			<-sem
			select {
			case acquired := <-resCh:
				if acquired {
					t.Fatalf("iter %d: acquired slot after ctx cancelled during wait", i)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: acquireParallelSlot hung", i)
			}
			if len(sem) != 0 {
				t.Fatalf("iter %d: leaked semaphore token (len=%d)", i, len(sem))
			}
		}
	})
}
