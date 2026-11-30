package cloudharness

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

type DeferQueue interface {
	Push(ctx context.Context, input InputMessage, messageID string) (bool, error)
	Drain(ctx context.Context, threadID ThreadID) ([]StepInput, error)
}

type MemoryDeferQueue struct {
	mu     sync.Mutex
	inputs map[ThreadID][]StepInput
}

func (q *MemoryDeferQueue) Push(_ context.Context, input InputMessage, messageID string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inputs == nil {
		q.inputs = make(map[ThreadID][]StepInput)
	}
	q.inputs[input.GroupID] = append(q.inputs[input.GroupID], StepInput{Message: input, DedupID: messageID})
	return true, nil
}

func (q *MemoryDeferQueue) Drain(_ context.Context, threadID ThreadID) ([]StepInput, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	inputs := q.inputs[threadID]
	delete(q.inputs, threadID)
	return inputs, nil
}

func (t *threadExecution) filterDeferrable(ctx context.Context, queue DeferQueue) ([]StepInput, error) {
	if queue == nil {
		return t.inputs, nil
	}
	if !waitingForCalls(t.pending) || t.inputsSettlePending() {
		deferred, err := queue.Drain(ctx, t.id)
		t.deferred = deferred
		return append(t.inputs, deferred...), err
	}
	var ready []StepInput
	for _, input := range t.inputs {
		if input.Message.Synthetic && !t.isProcessed(input.DedupID) {
			queued, err := queue.Push(ctx, input.Message, input.DedupID)
			if err != nil {
				return nil, err
			}
			if queued {
				continue
			}
		}
		ready = append(ready, input)
	}
	return ready, nil
}

func restoreDeferred(ctx context.Context, threads []*threadExecution, queue DeferQueue) error {
	var restoreErr error
	for _, thread := range threads {
		for _, input := range thread.deferred {
			queued, err := queue.Push(ctx, input.Message, input.DedupID)
			if err == nil && !queued {
				err = fmt.Errorf("defer queue rejected input %q", input.DedupID)
			}
			if err != nil {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("restore deferred input for thread %s: %w", thread.id, err))
			}
		}
	}
	return restoreErr
}

func waitingForCalls(work Work) bool {
	switch value := work.(type) {
	case ApprovalWork:
		return len(value.pendingCalls()) > 0
	case ToolWork:
		return len(value.unresolvedCalls()) > 0
	default:
		return false
	}
}

func (t *threadExecution) inputsSettlePending() bool {
	pending := t.pending
	for _, input := range t.inputs {
		if input.Message.Synthetic || t.isProcessed(input.DedupID) {
			continue
		}
		switch value := input.Message.Content.(type) {
		case UserMessage:
			if value.Text != "" {
				return true
			}
		case Approval:
			next, _, handled := applyApprovalInput(pending, value)
			if handled {
				pending = next
			}
		case ToolResult:
			next, _, handled := applyToolResultInput(pending, value)
			if handled {
				pending = next
			}
		}
		if _, ready := pending.(ModelWork); ready {
			return true
		}
	}
	return false
}
