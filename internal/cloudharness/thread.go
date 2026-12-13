package cloudharness

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
)

var ErrUnexpectedInput = errors.New("input does not match the pending work")

type Work interface {
	pendingWork()
}

type ModelWork struct {
	AutoExecuteTools bool
	UserChoiceTool   string
}

type ApprovalWork struct {
	Calls       []ToolCall
	ApprovalIDs []ToolCallID
	Approved    []ToolCall
	Results     []ToolResult
}

type UserChoiceWork struct {
	Calls       []ToolCall
	ApprovalIDs []ToolCallID
}

type ToolWork struct {
	Calls      []ToolCall
	Executed   []ToolResult
	Received   []ToolResult
	Dispatched bool
}

func (ModelWork) pendingWork()      {}
func (ApprovalWork) pendingWork()   {}
func (UserChoiceWork) pendingWork() {}
func (ToolWork) pendingWork()       {}

func (w ApprovalWork) pendingCalls() []ToolCall {
	var pending []ToolCall
	for _, call := range w.Calls {
		if len(w.ApprovalIDs) > 0 && !slices.Contains(w.ApprovalIDs, call.ID) {
			continue
		}
		if hasCall(w.Approved, call.ID) || hasResult(w.Results, call.ID) {
			continue
		}
		pending = append(pending, call)
	}
	return pending
}

func (w ToolWork) unresolvedCalls() []ToolCall {
	var unresolved []ToolCall
	for _, call := range w.Calls {
		if !hasResult(w.Received, call.ID) {
			unresolved = append(unresolved, call)
		}
	}
	return unresolved
}

func hasCall(calls []ToolCall, id ToolCallID) bool {
	return slices.ContainsFunc(calls, func(call ToolCall) bool { return call.ID == id })
}

func hasResult(results []ToolResult, id ToolCallID) bool {
	return slices.ContainsFunc(results, func(result ToolResult) bool { return result.CallID == id })
}

func orderedResults(calls []ToolCall, results []ToolResult) []Message {
	byID := make(map[ToolCallID]ToolResult, len(results))
	for _, result := range results {
		byID[result.CallID] = result
	}
	messages := make([]Message, 0, len(calls))
	for _, call := range calls {
		if result, ok := byID[call.ID]; ok {
			messages = append(messages, result)
		}
	}
	return messages
}

type Transition struct {
	Pending  Work
	Messages []Message
}

type StepOutcome interface {
	stepOutcome()
}

type Skipped struct{}

type Completed struct {
	FinishReason        FinishReason
	Usage               *Usage
	ContextWindow       uint
	RequestCompaction   bool
	PreCompactionTokens int64
	ContinueMessages    []InjectedMessage
}

func (Skipped) stepOutcome()   {}
func (Completed) stepOutcome() {}

type threadExecution struct {
	system   *AgentSystem
	id       ThreadID
	inputs   []StepInput
	pending  Work
	seen     map[string]struct{}
	buffered []MessageWithID
	deferred []StepInput
}

func (t *threadExecution) load(ctx context.Context, deferQueue DeferQueue) error {
	t.pending = t.system.memory.readThread(t.id).pending
	t.seen = make(map[string]struct{})
	inputs, err := t.filterDeferrable(ctx, deferQueue)
	t.inputs = inputs
	return err
}

func (t *threadExecution) step(ctx context.Context, notify func(ThreadID, AgentEvent)) (StepOutcome, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(t.inputs) == 0 {
		return Skipped{}, nil
	}
	pending, err := t.prepareInputs(ctx)
	if err != nil {
		return nil, err
	}
	outcome, pending, err := t.completeModel(ctx, pending, notify)
	if err != nil {
		return nil, err
	}
	switch work := pending.(type) {
	case ApprovalWork:
		t.system.memory.setPending(t.id, work)
		for _, call := range work.pendingCalls() {
			notify(t.id, AgentEvent{Kind: ToolApprovalRequested, Call: call})
		}
	case ToolWork:
		if err := t.dispatchTool(ctx, work, notify); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

func (t *threadExecution) prepareInputs(ctx context.Context) (Work, error) {
	pending := t.pending
	for _, input := range t.inputs {
		if err := t.storeInputMetadata(ctx, input.Message); err != nil {
			return nil, err
		}
		if t.isProcessed(input.DedupID) {
			continue
		}
		next, err := t.prepareInput(ctx, pending, input)
		if err != nil {
			return nil, err
		}
		pending = next
	}
	return pending, nil
}

func (t *threadExecution) storeInputMetadata(ctx context.Context, message InputMessage) error {
	if len(message.Metadata) == 0 {
		return nil
	}
	threadID := t.id
	if _, user := message.Content.(UserMessage); user {
		if err := t.system.memory.EnsureRootThread(ctx, threadID); err != nil {
			return err
		}
	}
	ancestors, err := t.system.memory.GetAncestorChain(ctx, threadID)
	if err != nil {
		return err
	}
	if len(ancestors) != 0 {
		threadID = ancestors[0].ThreadID
	}
	return t.system.memory.SetMetadata(ctx, threadID, message.Metadata)
}

func (t *threadExecution) isProcessed(dedupID string) bool {
	if dedupID == "" {
		return false
	}
	_, exists := t.seen[dedupID]
	return exists || t.system.memory.hasMessageID(t.id, dedupID)
}

func (t *threadExecution) prepareInput(ctx context.Context, pending Work, input StepInput) (Work, error) {
	var next Work = ModelWork{}
	var messages []Message
	switch content := input.Message.Content.(type) {
	case ResumeThread:
		return pending, nil
	case UserMessage:
		if err := t.system.memory.EnsureRootThread(ctx, t.id); err != nil {
			return nil, err
		}
		if content.Text == "" {
			return nil, fmt.Errorf("%w: %T while waiting on %T", ErrUnexpectedInput, content, pending)
		}
		messages = append(messages, interruptedToolResults(pending)...)
		messages = append(messages, content)
	case Approval:
		var handled bool
		next, messages, handled = applyApprovalInput(pending, content)
		if !handled {
			return pending, nil
		}
	case ToolResult:
		var handled bool
		next, messages, handled = applyToolResultInput(pending, content)
		if !handled {
			return pending, nil
		}
	default:
		return nil, fmt.Errorf("%w: unsupported batch input %T", ErrUnexpectedInput, content)
	}
	t.stageMessages(messages, input.DedupID)
	if input.DedupID != "" {
		t.seen[input.DedupID] = struct{}{}
	}
	return next, nil
}

func interruptedToolResults(pending Work) []Message {
	switch work := pending.(type) {
	case ApprovalWork:
		results := slices.Clone(work.Results)
		for _, call := range work.Calls {
			if !hasResult(results, call.ID) {
				results = append(results, ToolResult{CallID: call.ID, Text: ToolAbortedBeforeDispatchText, Failed: true})
			}
		}
		return orderedResults(work.Calls, results)
	case ToolWork:
		results := slices.Clone(work.Received)
		text := ToolAbortedBeforeDispatchText
		if work.Dispatched {
			text = ToolOutcomeUnknownText
		}
		for _, call := range work.Calls {
			if !hasResult(results, call.ID) {
				results = append(results, ToolResult{CallID: call.ID, Text: text, Failed: true})
			}
		}
		return orderedResults(work.Calls, results)
	default:
		return nil
	}
}

func applyApprovalInput(pending Work, approval Approval) (Work, []Message, bool) {
	work, waiting := pending.(ApprovalWork)
	if !waiting {
		return pending, nil, false
	}
	pendingCalls := work.pendingCalls()
	index := slices.IndexFunc(pendingCalls, func(call ToolCall) bool { return call.ID == approval.CallID })
	if index < 0 {
		return pending, nil, false
	}
	call := pendingCalls[index]
	work.Approved = slices.Clone(work.Approved)
	work.Results = slices.Clone(work.Results)
	if approval.Granted {
		work.Approved = append(work.Approved, call)
	} else {
		work.Results = append(work.Results, ToolResult{CallID: call.ID, Text: "The user denied this call.", Failed: true})
	}
	if len(work.pendingCalls()) > 0 {
		return work, nil, true
	}
	for _, item := range work.Calls {
		if !hasResult(work.Results, item.ID) {
			return ToolWork{Calls: slices.Clone(work.Calls), Received: work.Results}, nil, true
		}
	}
	return ModelWork{}, orderedResults(work.Calls, work.Results), true
}

func applyToolResultInput(pending Work, result ToolResult) (Work, []Message, bool) {
	work, waiting := pending.(ToolWork)
	if !waiting || !hasCall(work.Calls, result.CallID) || hasResult(work.Received, result.CallID) {
		return pending, nil, false
	}
	work.Received = append(slices.Clone(work.Received), result)
	if len(work.unresolvedCalls()) > 0 {
		return work, nil, true
	}
	return ModelWork{}, orderedResults(work.Calls, work.Received), true
}

func (t *threadExecution) stageMessages(messages []Message, inputID string) {
	for index, message := range messages {
		id := inputID
		if id == "" || index != len(messages)-1 {
			id = rand.Text()
		}
		t.buffered = append(t.buffered, MessageWithID{Message: message, ID: id})
	}
}

func (t *threadExecution) completeModel(ctx context.Context, pending Work, notify func(ThreadID, AgentEvent)) (StepOutcome, Work, error) {
	work, waiting := pending.(ModelWork)
	if !waiting {
		return Skipped{}, pending, nil
	}
	if t.system.model == nil {
		return nil, nil, errors.New("complete model work: model is required for pending completion")
	}
	history, _, err := t.system.memory.LoadHistory(ctx, t.id)
	if err != nil {
		return nil, nil, fmt.Errorf("complete model work: %w", err)
	}
	for _, message := range t.buffered {
		history = append(history, message.Message)
	}
	outcome, err := t.system.pipeline.RunModelStep(ctx, ModelStepInput{
		ThreadID:    t.id,
		Inputs:      t.inputs,
		History:     history,
		ModelPolicy: work,
	}, ModelStepHooks{
		HasMessageID: func(_ context.Context, id string) (bool, error) {
			return t.isProcessed(id), nil
		},
		OnInjected: func(_ context.Context, injected InjectedMessage) error {
			t.stageMessages([]Message{injected.Message}, injected.ID)
			if injected.ID != "" {
				t.seen[injected.ID] = struct{}{}
			}
			return nil
		},
		OnModelStart: func(context.Context) error {
			notify(t.id, AgentEvent{Kind: CompletionStarted})
			return nil
		},
		Attempt: func(runCtx context.Context, req ModelRequest) (ModelAttemptResult, error) {
			var completed ModelCompleted
			var callErr error
			if promptModel, ok := t.system.model.(PromptModel); ok {
				completed, callErr = promptModel.CompletePrompt(runCtx, req)
			} else {
				completed, callErr = t.system.model.Complete(runCtx, req.History)
			}
			return ModelAttemptResult{Completed: completed}, callErr
		},
		Commit: func(commitCtx context.Context, commit ModelStepCommit) error {
			t.stageMessages(commit.Transition.Messages, "")
			if err := t.system.memory.AppendMessages(commitCtx, t.id, t.buffered); err != nil {
				return err
			}
			t.system.memory.setPending(t.id, commit.Transition.Pending)
			return nil
		},
		OnContinue: func(continueCtx context.Context, messages []InjectedMessage) error {
			if t.system.Sender() == nil {
				return nil
			}
			for _, item := range messages {
				if err := t.system.Sender().SendToInputQueue(continueCtx, InputMessage{
					GroupID:   t.id,
					Content:   item.Message,
					Synthetic: true,
				}, item.ID); err != nil {
					return fmt.Errorf("enqueue turn continuation: %w", err)
				}
			}
			return nil
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("complete model work: %w", err)
	}
	notify(t.id, AgentEvent{Kind: CompletionFinished, Usage: outcome.Completed.Usage})
	return Completed{
		FinishReason:        outcome.Completed.FinishReason,
		Usage:               outcome.Completed.Usage,
		ContextWindow:       outcome.Completed.ContextWindow,
		RequestCompaction:   outcome.PostModel.RequestCompaction,
		PreCompactionTokens: outcome.PostModel.PreCompactionTokens,
		ContinueMessages:    outcome.ContinueMessages,
	}, outcome.Transition.Pending, nil
}

func (t *threadExecution) dispatchTool(ctx context.Context, work ToolWork, notify func(ThreadID, AgentEvent)) error {
	t.system.memory.setPending(t.id, work)
	if work.Dispatched {
		return nil
	}
	if t.system.Sender() == nil {
		return errors.New("input sender is required for tool results")
	}
	var toolStep *ToolStep
	if t.system.tools == nil && t.system.pipeline != nil {
		toolStep = t.system.pipeline.Tools().Snapshot()
	}
	for _, call := range work.Calls {
		if hasResult(work.Received, call.ID) || hasResult(work.Executed, call.ID) {
			continue
		}
		if t.system.tools == nil && t.system.pipeline == nil {
			return errors.New("tool executor is required for pending tool work")
		}
		notify(t.id, AgentEvent{Kind: ToolExecutionStarted, Call: call})
		var result ToolResult
		if t.system.tools != nil {
			result = t.system.tools.Execute(ctx, call)
		} else {
			outcome := t.system.pipeline.ToolPipeline().Execute(ctx, ToolExecution{
				ThreadID: t.id,
				Call:     call,
				Step:     toolStep,
			})
			result = outcome.Result
		}
		if result.CallID != call.ID {
			return fmt.Errorf("%w: tool result %q does not match call %q", ErrUnexpectedInput, result.CallID, call.ID)
		}
		work.Executed = append(work.Executed, result)
		t.system.memory.setPending(t.id, work)
	}
	for _, result := range work.Executed {
		if hasResult(work.Received, result.CallID) {
			continue
		}
		message := InputMessage{GroupID: t.id, Content: result}
		if err := t.system.Sender().SendToInputQueue(ctx, message, "tool-result:"+string(result.CallID)); err != nil {
			return fmt.Errorf("send tool result: %w", err)
		}
	}
	work.Dispatched = true
	t.system.memory.setPending(t.id, work)
	return nil
}
