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
	if t.system.task != nil {
		t.pending = t.system.task.Work
		return nil
	}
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
		if t.system.task == nil {
			t.system.memory.setPending(t.id, work)
		}
		for _, call := range work.pendingCalls() {
			notify(t.id, AgentEvent{Kind: ToolApprovalRequested, Call: call})
		}
	case ToolWork:
		if _, completed := outcome.(Completed); completed && t.system.task != nil {
			return outcome, nil
		}
		if err := t.dispatchTool(ctx, work, notify); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

func (t *threadExecution) prepareInputs(ctx context.Context) (Work, error) {
	if t.system.task != nil {
		return t.prepareClaimedInputs()
	}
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

func (t *threadExecution) prepareClaimedInputs() (Work, error) {
	if len(t.inputs) == 1 {
		switch event := t.inputs[0].Message.Content.(type) {
		case ResumeThread:
			switch t.pending.(type) {
			case ModelWork, ToolWork:
				return t.pending, nil
			default:
				return nil, fmt.Errorf("%w: unsupported claimed work %T", ErrUnexpectedInput, t.pending)
			}
		case UserMessage:
			if event.Text != "" {
				return t.system.task.ModelPolicy, nil
			}
			return nil, fmt.Errorf("%w: %T while waiting on %T", ErrUnexpectedInput, event, t.pending)
		}
	}
	work, waiting := t.pending.(ToolWork)
	if !waiting || len(work.Calls) == 0 || len(t.inputs) != len(work.Calls) {
		return nil, fmt.Errorf("%w: %T while waiting on %T", ErrUnexpectedInput, t.inputs[0].Message.Content, t.pending)
	}
	matched := make(map[ToolCallID]struct{}, len(work.Calls))
	for _, input := range t.inputs {
		result, ok := input.Message.Content.(ToolResult)
		if !ok || !hasCall(work.Calls, result.CallID) {
			return nil, fmt.Errorf("%w: %T while waiting on %T", ErrUnexpectedInput, input.Message.Content, t.pending)
		}
		if _, duplicate := matched[result.CallID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate tool result %q", ErrUnexpectedInput, result.CallID)
		}
		matched[result.CallID] = struct{}{}
	}
	return t.system.task.ModelPolicy, nil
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
				results = append(results, ToolResult{CallID: call.ID, Text: "The user interrupted this call.", Failed: true})
			}
		}
		return orderedResults(work.Calls, results)
	case ToolWork:
		results := slices.Clone(work.Received)
		for _, call := range work.Calls {
			if !hasResult(results, call.ID) {
				results = append(results, ToolResult{CallID: call.ID, Text: "The user interrupted this call.", Failed: true})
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
	result, postModel, err := t.runModel(ctx, notify)
	if err != nil {
		return nil, nil, fmt.Errorf("complete model work: %w", err)
	}
	next, err := t.commitModel(ctx, work, result.Message)
	if err != nil {
		return nil, nil, err
	}
	var continueMessages []InjectedMessage
	if next == nil && t.system.task == nil && t.system.pipeline != nil {
		history, _, _, loadErr := t.system.memory.LoadHistoryWithAncestors(ctx, t.id)
		if loadErr != nil {
			return nil, nil, loadErr
		}
		stopDecision, stopErr := t.system.pipeline.CheckTurnStopping(ctx, TurnStoppingInput{
			ThreadID:  t.id,
			Assistant: result.Message,
			History:   history,
			Usage:     result.Usage,
		})
		if stopErr != nil {
			return nil, nil, stopErr
		}
		continueMessages = stopDecision.ContinueMessages
		if len(continueMessages) > 0 && t.system.Sender() != nil {
			for _, item := range continueMessages {
				if err := t.system.Sender().SendToInputQueue(ctx, InputMessage{
					GroupID:   t.id,
					Content:   item.Message,
					Synthetic: true,
				}, item.ID); err != nil {
					return nil, nil, fmt.Errorf("enqueue turn continuation: %w", err)
				}
			}
		}
	}
	notify(t.id, AgentEvent{Kind: CompletionFinished, Usage: result.Usage})
	return Completed{
		Usage:               result.Usage,
		ContextWindow:       result.ContextWindow,
		RequestCompaction:   postModel.RequestCompaction,
		PreCompactionTokens: postModel.PreCompactionTokens,
		ContinueMessages:    continueMessages,
	}, next, nil
}

func (t *threadExecution) runModel(ctx context.Context, notify func(ThreadID, AgentEvent)) (ModelCompleted, PostModelDecision, error) {
	if t.system.task != nil {
		if t.system.task.CompleteModel == nil || t.system.task.CommitModel == nil {
			return ModelCompleted{}, PostModelDecision{}, errors.New("claimed model task requires completion and commit")
		}
		notify(t.id, AgentEvent{Kind: CompletionStarted})
		result, err := t.system.task.CompleteModel(ctx)
		return result, PostModelDecision{}, err
	}
	if t.system.model == nil {
		return ModelCompleted{}, PostModelDecision{}, errors.New("model is required for pending completion")
	}
	history, _, _, err := t.system.memory.LoadHistoryWithAncestors(ctx, t.id)
	if err != nil {
		return ModelCompleted{}, PostModelDecision{}, err
	}
	for _, message := range t.buffered {
		history = append(history, message.Message)
	}
	if t.system.pipeline == nil {
		notify(t.id, AgentEvent{Kind: CompletionStarted})
		result, err := t.system.model.Complete(ctx, history)
		return result, PostModelDecision{}, err
	}
	preStep, err := t.system.pipeline.PrepareStep(ctx, PrepareStepInput{
		ThreadID: t.id,
		Inputs:   t.inputs,
		History:  history,
	})
	if err != nil {
		return ModelCompleted{}, PostModelDecision{}, err
	}
	history = preStep.History
	for _, injected := range preStep.InjectedMessages {
		if t.isProcessed(injected.ID) {
			continue
		}
		t.stageMessages([]Message{injected.Message}, injected.ID)
		if injected.ID != "" {
			t.seen[injected.ID] = struct{}{}
		}
		history = append(history, injected.Message)
	}
	projectedHistory, err := t.system.pipeline.ProjectHistory(ctx, HistoryProjectionInput{
		ThreadID: t.id,
	}, history)
	if err != nil {
		return ModelCompleted{}, PostModelDecision{}, err
	}
	notify(t.id, AgentEvent{Kind: CompletionStarted})
	outcome, err := t.system.pipeline.ExecuteModel(ctx, ModelExecutionInput{
		ThreadID: t.id,
		Prompt:   preStep.Prompt,
		History:  projectedHistory,
	}, func(runCtx context.Context, req ModelRequest) (ModelAttemptResult, error) {
		var completed ModelCompleted
		var callErr error
		if promptModel, ok := t.system.model.(PromptModel); ok {
			completed, callErr = promptModel.CompletePrompt(runCtx, req)
		} else {
			completed, callErr = t.system.model.Complete(runCtx, req.History)
		}
		return ModelAttemptResult{Completed: completed}, callErr
	})
	if err != nil {
		return ModelCompleted{}, PostModelDecision{}, err
	}
	return outcome.Completed, outcome.PostModel, nil
}

func (t *threadExecution) commitModel(ctx context.Context, work ModelWork, message AssistantMessage) (Work, error) {
	transition, err := modelTransition(work, message)
	if err != nil {
		return nil, err
	}
	if task := t.system.task; task != nil {
		if err := task.CommitModel(ctx, transition); err != nil {
			return nil, err
		}
	} else {
		t.stageMessages(transition.Messages, "")
		if err := t.system.memory.AppendMessages(ctx, t.id, t.buffered); err != nil {
			return nil, err
		}
		t.system.memory.setPending(t.id, transition.Pending)
	}
	return transition.Pending, nil
}

func modelTransition(work ModelWork, message AssistantMessage) (Transition, error) {
	transition := Transition{Messages: []Message{message}}
	if len(message.Calls) == 0 {
		if message.Text == "" {
			return Transition{}, fmt.Errorf("%w: incomplete model response", ErrUnexpectedInput)
		}
		return transition, nil
	}
	seen := make(map[ToolCallID]struct{}, len(message.Calls))
	hasChoice := false
	ids := make([]ToolCallID, 0, len(message.Calls))
	for _, call := range message.Calls {
		if call.ID == "" || call.Name == "" {
			return Transition{}, fmt.Errorf("%w: incomplete model response", ErrUnexpectedInput)
		}
		if _, duplicate := seen[call.ID]; duplicate {
			return Transition{}, fmt.Errorf("%w: duplicate tool call %q", ErrUnexpectedInput, call.ID)
		}
		seen[call.ID] = struct{}{}
		ids = append(ids, call.ID)
		if work.UserChoiceTool != "" && call.Name == work.UserChoiceTool {
			hasChoice = true
		}
	}
	calls := slices.Clone(message.Calls)
	switch {
	case hasChoice:
		transition.Pending = UserChoiceWork{Calls: calls}
	case work.AutoExecuteTools:
		transition.Pending = ToolWork{Calls: calls}
	default:
		transition.Pending = ApprovalWork{Calls: calls, ApprovalIDs: ids}
	}
	return transition, nil
}

func (t *threadExecution) dispatchTool(ctx context.Context, work ToolWork, notify func(ThreadID, AgentEvent)) error {
	if t.system.task != nil {
		if t.system.task.DispatchTool == nil {
			return errors.New("claimed tool task requires dispatch")
		}
		for _, call := range work.Calls {
			notify(t.id, AgentEvent{Kind: ToolExecutionStarted, Call: call})
		}
		return t.system.task.DispatchTool(ctx, work)
	}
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
