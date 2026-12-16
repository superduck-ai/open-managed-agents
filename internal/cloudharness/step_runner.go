package cloudharness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
)

const DefaultMaxModelErrorRetries = 16

type executionStateKey struct{}

type ExecutionState struct {
	mu     sync.Mutex
	values map[any]any
}

func ExecutionStateFromContext(ctx context.Context) *ExecutionState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(executionStateKey{}).(*ExecutionState)
	return state
}

func (s *ExecutionState) Get(key any) (any, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.values[key]
	return value, ok
}

func (s *ExecutionState) Set(key, value any) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = make(map[any]any)
	}
	s.values[key] = value
}

type ModelRequest struct {
	Prompt  AssembledPrompt
	History []Message
}

type PromptModel interface {
	Model
	CompletePrompt(context.Context, ModelRequest) (ModelCompleted, error)
}

type ModelAttemptResult struct {
	AdmissionDenied    bool
	RequiresSettlement bool
	Completed          ModelCompleted
	ErrorType          string
	Streamed           bool
}

type ModelAttemptFunc func(ctx context.Context, req ModelRequest) (ModelAttemptResult, error)

type PrepareStepInput struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	PromptInput              PromptAssembleInput
	Inputs                   []StepInput
	History                  []Message
}

type ModelExecutionInput struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	PromptInput              PromptAssembleInput
	Inputs                   []StepInput
	Prompt                   AssembledPrompt
	History                  []Message
	MaxErrorRetries          int
	DisableErrorRetry        bool
	HasMessageID             func(ctx context.Context, id string) (bool, error)
	OnInjected               func(ctx context.Context, injected InjectedMessage) error
}

type ModelExecutionOutcome struct {
	Completed    ModelCompleted
	PostModel    PostModelDecision
	Attempts     int
	FinalPrompt  AssembledPrompt
	FinalHistory []Message
	Injected     []InjectedMessage
}

type ModelStepInput struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	APIBackend               string
	Effort                   string
	ContextWindow            int64
	ReservedCompletionTokens int64
	Tools                    []ToolSchema
	PromptInput              PromptAssembleInput
	Prompt                   AssembledPrompt
	SkipPrepare              bool
	Inputs                   []StepInput
	History                  []Message
	ModelPolicy              ModelWork
	MaxErrorRetries          int
	DisableErrorRetry        bool
}

type ModelStepCommit struct {
	Completed        ModelCompleted
	PostModel        PostModelDecision
	Transition       Transition
	Injected         []InjectedMessage
	ContinueMessages []InjectedMessage
	FinalPrompt      AssembledPrompt
	FinalHistory     []Message
	Attempts         int
}

type ModelStepHooks struct {
	HasMessageID func(ctx context.Context, id string) (bool, error)
	OnInjected   func(ctx context.Context, injected InjectedMessage) error
	OnModelStart func(ctx context.Context) error
	Attempt      ModelAttemptFunc
	Commit       func(ctx context.Context, commit ModelStepCommit) error
	OnContinue   func(ctx context.Context, messages []InjectedMessage) error
}

type ModelStepOutcome struct {
	Completed        ModelCompleted
	PostModel        PostModelDecision
	Transition       Transition
	Injected         []InjectedMessage
	ContinueMessages []InjectedMessage
	FinalPrompt      AssembledPrompt
	FinalHistory     []Message
	Attempts         int
}

func ComputeModelTransition(work ModelWork, completed ModelCompleted) (Transition, error) {
	message := completed.Message
	if completed.FinishReason == FinishReasonMaxTokens {
		message = message.WithoutToolCalls()
		if !message.HasContent() {
			return Transition{}, nil
		}
		return Transition{Messages: []Message{message}}, nil
	}
	calls := message.ToolCalls()
	if len(calls) == 0 {
		if !message.HasContent() {
			return Transition{}, nil
		}
		return Transition{Messages: []Message{message}}, nil
	}
	transition := Transition{Messages: []Message{message}}
	seen := make(map[ToolCallID]struct{}, len(calls))
	hasChoice := false
	ids := make([]ToolCallID, 0, len(calls))
	for _, call := range calls {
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

func (p *StepPipeline) RunModelStep(ctx context.Context, input ModelStepInput, hooks ModelStepHooks) (ModelStepOutcome, error) {
	if hooks.Attempt == nil {
		return ModelStepOutcome{}, errors.New("model attempt handler is required")
	}
	prompt, projectedHistory, injected, err := p.prepareModelStep(ctx, input, hooks)
	if err != nil {
		return ModelStepOutcome{}, err
	}
	if hooks.OnModelStart != nil {
		if err := hooks.OnModelStart(ctx); err != nil {
			return ModelStepOutcome{}, err
		}
	}
	modelID := cmp.Or(input.ModelID, input.PromptInput.ModelID)
	tools := resolveStepToolSchemas(input.Tools, input.PromptInput.Tools)
	execOutcome, err := p.ExecuteModel(ctx, ModelExecutionInput{
		ThreadID:                 input.ThreadID,
		Provider:                 input.Provider,
		ModelID:                  modelID,
		APIBackend:               input.APIBackend,
		Effort:                   input.Effort,
		ContextWindow:            input.ContextWindow,
		ReservedCompletionTokens: input.ReservedCompletionTokens,
		Tools:                    tools,
		PromptInput:              input.PromptInput,
		Inputs:                   input.Inputs,
		Prompt:                   prompt,
		History:                  projectedHistory,
		MaxErrorRetries:          input.MaxErrorRetries,
		DisableErrorRetry:        input.DisableErrorRetry,
		HasMessageID:             hooks.HasMessageID,
		OnInjected:               hooks.OnInjected,
	}, hooks.Attempt)
	if err != nil {
		return ModelStepOutcome{}, err
	}
	if len(execOutcome.Injected) > 0 {
		injected = append(injected, execOutcome.Injected...)
	}
	transition, err := ComputeModelTransition(input.ModelPolicy, execOutcome.Completed)
	if err != nil {
		return ModelStepOutcome{}, err
	}
	var continueMessages []InjectedMessage
	if transition.Pending == nil {
		var stopErr error
		continueMessages, stopErr = p.checkTurnStoppingMessages(ctx, input.ThreadID, execOutcome)
		if stopErr != nil {
			return ModelStepOutcome{}, stopErr
		}
	}
	if hooks.Commit != nil {
		if err := hooks.Commit(ctx, ModelStepCommit{
			Completed:        execOutcome.Completed,
			PostModel:        execOutcome.PostModel,
			Transition:       transition,
			Injected:         injected,
			ContinueMessages: continueMessages,
			FinalPrompt:      execOutcome.FinalPrompt,
			FinalHistory:     execOutcome.FinalHistory,
			Attempts:         execOutcome.Attempts,
		}); err != nil {
			return ModelStepOutcome{}, err
		}
	}
	outcome := ModelStepOutcome{
		Completed:        execOutcome.Completed,
		PostModel:        execOutcome.PostModel,
		Transition:       transition,
		Injected:         injected,
		ContinueMessages: continueMessages,
		FinalPrompt:      execOutcome.FinalPrompt,
		FinalHistory:     execOutcome.FinalHistory,
		Attempts:         execOutcome.Attempts,
	}
	if len(continueMessages) > 0 && hooks.OnContinue != nil {
		if err := hooks.OnContinue(ctx, continueMessages); err != nil {
			return outcome, err
		}
	}
	return outcome, nil
}

func (p *StepPipeline) prepareModelStep(ctx context.Context, input ModelStepInput, hooks ModelStepHooks) (AssembledPrompt, []Message, []InjectedMessage, error) {
	if input.SkipPrepare {
		return input.Prompt, input.History, nil, nil
	}
	preStep, err := p.PrepareStep(ctx, PrepareStepInput{
		ThreadID:                 input.ThreadID,
		Provider:                 input.Provider,
		ModelID:                  input.ModelID,
		APIBackend:               input.APIBackend,
		Effort:                   input.Effort,
		ContextWindow:            input.ContextWindow,
		ReservedCompletionTokens: input.ReservedCompletionTokens,
		Tools:                    resolveStepToolSchemas(input.Tools, input.PromptInput.Tools),
		PromptInput:              input.PromptInput,
		Inputs:                   input.Inputs,
		History:                  input.History,
	})
	if err != nil {
		return AssembledPrompt{}, nil, nil, err
	}
	history, injected, err := appendInjectedMessages(ctx, preStep.History, preStep.InjectedMessages, nil, hooks.HasMessageID, hooks.OnInjected)
	if err != nil {
		return AssembledPrompt{}, nil, nil, err
	}
	modelID := cmp.Or(input.ModelID, input.PromptInput.ModelID)
	projectedHistory, err := p.ProjectHistory(ctx, HistoryProjectionInput{
		ThreadID: input.ThreadID,
		ModelID:  modelID,
	}, history)
	if err != nil {
		return AssembledPrompt{}, nil, nil, err
	}
	return preStep.Prompt, projectedHistory, injected, nil
}

func (p *StepPipeline) checkTurnStoppingMessages(
	ctx context.Context,
	threadID ThreadID,
	execOutcome ModelExecutionOutcome,
) ([]InjectedMessage, error) {
	assistant := execOutcome.Completed.Message
	if execOutcome.Completed.FinishReason == FinishReasonMaxTokens {
		assistant = assistant.WithoutToolCalls()
	}
	fullHistory := slices.Clone(execOutcome.FinalHistory)
	if assistant.HasContent() {
		fullHistory = append(fullHistory, assistant)
	}
	decision, err := p.CheckTurnStopping(ctx, TurnStoppingInput{
		ThreadID:     threadID,
		Assistant:    assistant,
		FinishReason: execOutcome.Completed.FinishReason,
		History:      fullHistory,
		Usage:        execOutcome.Completed.Usage,
	})
	if err != nil {
		return nil, err
	}
	return decision.ContinueMessages, nil
}

func (p *StepPipeline) PrepareStep(ctx context.Context, input PrepareStepInput) (PreStepDecision, error) {
	promptInput := input.PromptInput
	if promptInput.ThreadID == "" {
		promptInput.ThreadID = input.ThreadID
	}
	prompt, err := p.AssemblePrompt(ctx, promptInput)
	if err != nil {
		return PreStepDecision{}, err
	}
	modelID := cmp.Or(input.ModelID, promptInput.ModelID)
	decision, err := p.RunPreStep(ctx, PreStepRequest{
		ThreadID:                 input.ThreadID,
		Provider:                 input.Provider,
		ModelID:                  modelID,
		APIBackend:               input.APIBackend,
		Effort:                   input.Effort,
		ContextWindow:            input.ContextWindow,
		ReservedCompletionTokens: input.ReservedCompletionTokens,
		Tools:                    resolveStepToolSchemas(input.Tools, promptInput.Tools),
		Inputs:                   input.Inputs,
		History:                  input.History,
		Prompt:                   prompt,
		RefreshContexts: func(refreshCtx context.Context, current AssembledPrompt) (AssembledPrompt, error) {
			return p.RefreshPromptContexts(refreshCtx, current, promptInput)
		},
	})
	if err != nil {
		return PreStepDecision{}, err
	}
	if decision.Reject {
		return decision, &StepRejectedError{Reason: decision.RejectReason}
	}
	decision.Prompt = p.enforcePromptInvariants(decision.Prompt, prompt, promptInput.SuppressOptionalContext)
	return decision, nil
}

func (p *StepPipeline) ExecuteModel(ctx context.Context, input ModelExecutionInput, attempt ModelAttemptFunc) (ModelExecutionOutcome, error) {
	ctx = context.WithValue(ctx, executionStateKey{}, &ExecutionState{})
	maxRetries := input.MaxErrorRetries
	if input.DisableErrorRetry {
		maxRetries = 0
	} else if maxRetries <= 0 {
		maxRetries = DefaultMaxModelErrorRetries
	}
	baselinePrompt := input.Prompt
	activePrompt := input.Prompt
	activeHistory := input.History
	attemptHistory := input.History
	var retryInjected []InjectedMessage
	var seenInjected map[string]struct{}
	for attemptIndex := 0; ; attemptIndex++ {
		result, attemptErr := attempt(ctx, ModelRequest{
			Prompt:  activePrompt,
			History: attemptHistory,
		})
		if attemptErr == nil {
			contextWindow := input.ContextWindow
			if contextWindow <= 0 && result.Completed.ContextWindow > 0 {
				contextWindow = int64(result.Completed.ContextWindow)
			}
			estimatedInput := EstimatePromptTokens(activePrompt.System, attemptHistory, activePrompt.RuntimeReminder)
			postDecision, postErr := p.RunPostModel(ctx, PostModelRequest{
				ThreadID:                 input.ThreadID,
				Provider:                 input.Provider,
				ModelID:                  input.ModelID,
				APIBackend:               input.APIBackend,
				Effort:                   input.Effort,
				ContextWindow:            contextWindow,
				ReservedCompletionTokens: input.ReservedCompletionTokens,
				Tools:                    input.Tools,
				Prompt:                   activePrompt,
				EstimatedInput:           estimatedInput,
				EstimatedOutput:          EstimateAssistantTokens(result.Completed.Message),
				Usage:                    result.Completed.Usage,
				Assistant:                result.Completed.Message,
				History:                  attemptHistory,
			})
			if postErr != nil {
				return ModelExecutionOutcome{}, postErr
			}
			return ModelExecutionOutcome{
				Completed:    result.Completed,
				PostModel:    postDecision,
				Attempts:     attemptIndex + 1,
				FinalPrompt:  activePrompt,
				FinalHistory: attemptHistory,
				Injected:     retryInjected,
			}, nil
		}
		if result.AdmissionDenied || ctx.Err() != nil || attemptIndex >= maxRetries {
			return ModelExecutionOutcome{}, attemptErr
		}
		decision, err := p.RunModelError(ctx, ModelErrorRequest{
			ThreadID:                 input.ThreadID,
			Provider:                 input.Provider,
			ModelID:                  input.ModelID,
			APIBackend:               input.APIBackend,
			Effort:                   input.Effort,
			Attempt:                  attemptIndex,
			Streamed:                 result.Streamed,
			RequiresSettlement:       result.RequiresSettlement,
			Error:                    attemptErr,
			ErrorType:                result.ErrorType,
			ContextWindow:            input.ContextWindow,
			ReservedCompletionTokens: input.ReservedCompletionTokens,
			Tools:                    input.Tools,
			History:                  activeHistory,
			Prompt:                   activePrompt,
		})
		if err != nil {
			return ModelExecutionOutcome{}, err
		}
		if decision.Action != ModelErrorRetry {
			return ModelExecutionOutcome{}, cmp.Or(decision.Err, attemptErr)
		}
		if decision.History != nil {
			activeHistory = decision.History
		}
		if hasAssembledPromptOverride(decision.Prompt) {
			activePrompt = decision.Prompt
		}
		if seenInjected == nil {
			seenInjected = make(map[string]struct{})
		}
		nextPrompt, nextHistory, nextAttemptHistory, added, retryErr := p.prepareRetryAttempt(
			ctx,
			input,
			baselinePrompt,
			attemptIndex+1,
			activePrompt,
			activeHistory,
			seenInjected,
		)
		if retryErr != nil {
			return ModelExecutionOutcome{}, retryErr
		}
		activePrompt = nextPrompt
		activeHistory = nextHistory
		attemptHistory = nextAttemptHistory
		if len(added) > 0 {
			retryInjected = append(retryInjected, added...)
		}
	}
}

func appendInjectedMessages(
	ctx context.Context,
	history []Message,
	candidates []InjectedMessage,
	seen map[string]struct{},
	hasMessageID func(ctx context.Context, id string) (bool, error),
	onInjected func(ctx context.Context, injected InjectedMessage) error,
) ([]Message, []InjectedMessage, error) {
	if len(candidates) == 0 {
		return history, nil, nil
	}
	var injected []InjectedMessage
	for _, item := range candidates {
		if item.ID != "" {
			if _, dup := seen[item.ID]; dup {
				continue
			}
			if hasMessageID != nil {
				present, checkErr := hasMessageID(ctx, item.ID)
				if checkErr != nil {
					return nil, nil, checkErr
				}
				if present {
					continue
				}
			}
			if seen == nil {
				seen = make(map[string]struct{})
			}
			seen[item.ID] = struct{}{}
		}
		if onInjected != nil {
			if err := onInjected(ctx, item); err != nil {
				return nil, nil, err
			}
		}
		history = append(history, item.Message)
		injected = append(injected, item)
	}
	return history, injected, nil
}

func (p *StepPipeline) prepareRetryAttempt(
	ctx context.Context,
	input ModelExecutionInput,
	baselinePrompt AssembledPrompt,
	attempt int,
	currentPrompt AssembledPrompt,
	currentHistory []Message,
	seenInjected map[string]struct{},
) (AssembledPrompt, []Message, []Message, []InjectedMessage, error) {
	promptInput := input.PromptInput
	if promptInput.ThreadID == "" {
		promptInput.ThreadID = input.ThreadID
	}
	if promptInput.ModelID == "" {
		promptInput.ModelID = input.ModelID
	}
	refreshedPrompt, err := p.RefreshPromptContexts(ctx, currentPrompt, promptInput)
	if err != nil {
		return AssembledPrompt{}, nil, nil, nil, err
	}
	retryDecision, err := p.RunRetryContext(ctx, RetryContextRequest{
		ThreadID:                 input.ThreadID,
		Provider:                 input.Provider,
		ModelID:                  cmp.Or(input.ModelID, promptInput.ModelID),
		APIBackend:               input.APIBackend,
		Effort:                   input.Effort,
		Attempt:                  attempt,
		ContextWindow:            input.ContextWindow,
		ReservedCompletionTokens: input.ReservedCompletionTokens,
		Tools:                    resolveStepToolSchemas(input.Tools, promptInput.Tools),
		Inputs:                   input.Inputs,
		History:                  currentHistory,
		Prompt:                   refreshedPrompt,
		RefreshContexts: func(refreshCtx context.Context, current AssembledPrompt) (AssembledPrompt, error) {
			return p.RefreshPromptContexts(refreshCtx, current, promptInput)
		},
	})
	if err != nil {
		return AssembledPrompt{}, nil, nil, nil, err
	}
	finalPrompt := p.enforcePromptInvariants(retryDecision.Prompt, baselinePrompt, promptInput.SuppressOptionalContext)
	nextHistory, added, err := appendInjectedMessages(
		ctx,
		currentHistory,
		retryDecision.InjectedMessages,
		seenInjected,
		input.HasMessageID,
		input.OnInjected,
	)
	if err != nil {
		return AssembledPrompt{}, nil, nil, nil, err
	}
	projectedHistory, err := p.ProjectHistory(ctx, HistoryProjectionInput{
		ThreadID: input.ThreadID,
		ModelID:  cmp.Or(input.ModelID, promptInput.ModelID),
	}, nextHistory)
	if err != nil {
		return AssembledPrompt{}, nil, nil, nil, err
	}
	return finalPrompt, nextHistory, projectedHistory, added, nil
}

func hasAssembledPromptOverride(prompt AssembledPrompt) bool {
	return prompt.System != "" || prompt.RuntimeReminder != "" || len(prompt.Sections) > 0 || len(prompt.Contexts) > 0
}

func resolveStepToolSchemas(explicit []ToolSchema, step *ToolStep) []ToolSchema {
	if len(explicit) > 0 {
		return explicit
	}
	if step != nil {
		return step.Schemas()
	}
	return nil
}
