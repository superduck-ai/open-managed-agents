package executor

import (
	"context"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
)

type batchSlot struct {
	prepared   preparedCall
	dispatched tools.DispatchResult
	err        error
	skipped    bool
}

func (e *Executor) ExecuteBatch(ctx context.Context, step *harness.ToolStep, threadID harness.ThreadID, calls []harness.ToolCall) ([]tools.ExecutionOutcome, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	outcomes := make([]tools.ExecutionOutcome, len(calls))
	index := 0
	for index < len(calls) {
		if ctx != nil && ctx.Err() != nil {
			for ; index < len(calls); index++ {
				outcomes[index] = e.synthesizeAbortedOutcome(ctx, step, threadID, calls[index])
			}
			return outcomes, nil
		}
		if !isCallConcurrencySafe(step, calls[index]) {
			outcome, err := e.Execute(ctx, harness.ToolExecution{
				ThreadID: threadID,
				Call:     calls[index],
				Step:     step,
			})
			if err != nil {
				return nil, err
			}
			outcomes[index] = outcome
			index++
			continue
		}
		end := index + 1
		for end < len(calls) && isCallConcurrencySafe(step, calls[end]) {
			end++
		}
		groupOutcomes, err := e.executeParallelGroup(ctx, step, threadID, calls[index:end])
		if err != nil {
			return nil, err
		}
		copy(outcomes[index:end], groupOutcomes)
		index = end
	}
	return outcomes, nil
}

func (e *Executor) executeParallelGroup(ctx context.Context, step *harness.ToolStep, threadID harness.ThreadID, calls []harness.ToolCall) ([]tools.ExecutionOutcome, error) {
	slots := make([]batchSlot, len(calls))
	sem := make(chan struct{}, e.maxParallelCalls)
	var wg sync.WaitGroup

	for i, call := range calls {
		if ctx != nil && ctx.Err() != nil {
			for j := i; j < len(calls); j++ {
				slots[j].skipped = true
			}
			break
		}
		prepared := e.prepareCall(ctx, harness.ToolExecution{
			ThreadID: threadID,
			Call:     call,
			Step:     step,
		})
		slots[i].prepared = prepared
		if prepared.settled {
			continue
		}
		if !acquireParallelSlot(ctx, sem) {
			for j := i; j < len(calls); j++ {
				slots[j].skipped = true
			}
			wg.Wait()
			return e.collectGroupOutcomes(ctx, step, threadID, calls, slots)
		}
		wg.Add(1)
		go func(slotIndex int, exec harness.ToolExecution) {
			defer wg.Done()
			defer func() { <-sem }()
			dispatched, err := e.dispatchCall(ctx, exec)
			slots[slotIndex].dispatched = dispatched
			slots[slotIndex].err = err
		}(i, prepared.exec)
	}
	wg.Wait()
	return e.collectGroupOutcomes(ctx, step, threadID, calls, slots)
}

func acquireParallelSlot(ctx context.Context, sem chan struct{}) bool {
	if ctx == nil {
		sem <- struct{}{}
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	select {
	case sem <- struct{}{}:
		if ctx.Err() != nil {
			<-sem
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *Executor) collectGroupOutcomes(ctx context.Context, step *harness.ToolStep, threadID harness.ThreadID, calls []harness.ToolCall, slots []batchSlot) ([]tools.ExecutionOutcome, error) {
	outcomes := make([]tools.ExecutionOutcome, len(calls))
	for i, slot := range slots {
		if slot.skipped {
			outcomes[i] = e.synthesizeAbortedOutcome(ctx, step, threadID, calls[i])
			continue
		}
		if slot.prepared.settled {
			outcomes[i] = slot.prepared.outcome
			continue
		}
		if slot.err != nil {
			return nil, slot.err
		}
		outcomes[i] = e.completeDispatched(ctx, slot.prepared.exec, slot.dispatched)
	}
	return outcomes, nil
}

func (e *Executor) synthesizeAbortedOutcome(ctx context.Context, step *harness.ToolStep, threadID harness.ThreadID, call harness.ToolCall) tools.ExecutionOutcome {
	resolved, _ := resolveExecution(harness.ToolExecution{
		ThreadID: threadID,
		Call:     call,
		Step:     step,
	})
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	return e.finalizeFailure(baseCtx, resolved, harness.ToolAbortedBeforeDispatchText, false)
}

func isCallConcurrencySafe(step *harness.ToolStep, call harness.ToolCall) bool {
	if step == nil {
		return false
	}
	def, ok := step.Lookup(call.Name)
	if !ok {
		return false
	}
	return def.ConcurrencySafe(call.Arguments)
}
