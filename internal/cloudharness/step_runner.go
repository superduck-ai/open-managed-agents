package cloudharness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
)

const DefaultMaxModelErrorRetries = 16

type ModelRequest struct {
	Prompt  AssembledPrompt
	History []Message
}

type PromptModel interface {
	Model
	CompletePrompt(context.Context, ModelRequest) (ModelCompleted, error)
}

type ModelAttemptResult struct {
	Completed ModelCompleted
	ErrorType string
	Streamed  bool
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
	Prompt                   AssembledPrompt
	History                  []Message
	MaxErrorRetries          int
	DisableErrorRetry        bool
}

type ModelExecutionOutcome struct {
	Completed    ModelCompleted
	PostModel    PostModelDecision
	Attempts     int
	FinalPrompt  AssembledPrompt
	FinalHistory []Message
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
	Completed    ModelCompleted
	PostModel    PostModelDecision
	Transition   Transition
	Injected     []InjectedMessage
	FinalPrompt  AssembledPrompt
	FinalHistory []Message
	Attempts     int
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
		message.Calls = nil
		if message.Text == "" && len(message.Reasoning) == 0 {
			return Transition{}, nil
		}
		return Transition{Messages: []Message{message}}, nil
	}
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
		Prompt:                   prompt,
		History:                  projectedHistory,
		MaxErrorRetries:          input.MaxErrorRetries,
		DisableErrorRetry:        input.DisableErrorRetry,
	}, hooks.Attempt)
	if err != nil {
		return ModelStepOutcome{}, err
	}
	transition, err := ComputeModelTransition(input.ModelPolicy, execOutcome.Completed)
	if err != nil {
		return ModelStepOutcome{}, err
	}
	if hooks.Commit != nil {
		if err := hooks.Commit(ctx, ModelStepCommit{
			Completed:    execOutcome.Completed,
			PostModel:    execOutcome.PostModel,
			Transition:   transition,
			Injected:     injected,
			FinalPrompt:  execOutcome.FinalPrompt,
			FinalHistory: execOutcome.FinalHistory,
			Attempts:     execOutcome.Attempts,
		}); err != nil {
			return ModelStepOutcome{}, err
		}
	}
	outcome := ModelStepOutcome{
		Completed:    execOutcome.Completed,
		PostModel:    execOutcome.PostModel,
		Transition:   transition,
		Injected:     injected,
		FinalPrompt:  execOutcome.FinalPrompt,
		FinalHistory: execOutcome.FinalHistory,
		Attempts:     execOutcome.Attempts,
	}
	if transition.Pending == nil {
		continueMessages, stopErr := p.runTurnStopping(ctx, input.ThreadID, execOutcome, hooks.OnContinue)
		if stopErr != nil {
			return outcome, stopErr
		}
		outcome.ContinueMessages = continueMessages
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
	history := preStep.History
	var injected []InjectedMessage
	var seenInjected map[string]struct{}
	for _, item := range preStep.InjectedMessages {
		if item.ID != "" {
			if _, dup := seenInjected[item.ID]; dup {
				continue
			}
			if hooks.HasMessageID != nil {
				present, checkErr := hooks.HasMessageID(ctx, item.ID)
				if checkErr != nil {
					return AssembledPrompt{}, nil, nil, checkErr
				}
				if present {
					continue
				}
			}
			if seenInjected == nil {
				seenInjected = make(map[string]struct{})
			}
			seenInjected[item.ID] = struct{}{}
		}
		if hooks.OnInjected != nil {
			if err := hooks.OnInjected(ctx, item); err != nil {
				return AssembledPrompt{}, nil, nil, err
			}
		}
		history = append(history, item.Message)
		injected = append(injected, item)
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

func (p *StepPipeline) runTurnStopping(
	ctx context.Context,
	threadID ThreadID,
	execOutcome ModelExecutionOutcome,
	onContinue func(ctx context.Context, messages []InjectedMessage) error,
) ([]InjectedMessage, error) {
	assistant := execOutcome.Completed.Message
	if execOutcome.Completed.FinishReason == FinishReasonMaxTokens {
		assistant.Calls = nil
	}
	fullHistory := append(slices.Clone(execOutcome.FinalHistory), assistant)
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
	if len(decision.ContinueMessages) > 0 && onContinue != nil {
		if err := onContinue(ctx, decision.ContinueMessages); err != nil {
			return nil, err
		}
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
		return decision, fmt.Errorf("%w: %s", ErrStepRejected, decision.RejectReason)
	}
	decision.Prompt = p.enforcePromptInvariants(decision.Prompt, prompt, promptInput.SuppressOptionalContext)
	return decision, nil
}

func (p *StepPipeline) ExecuteModel(ctx context.Context, input ModelExecutionInput, attempt ModelAttemptFunc) (ModelExecutionOutcome, error) {
	maxRetries := input.MaxErrorRetries
	if input.DisableErrorRetry {
		maxRetries = 0
	} else if maxRetries <= 0 {
		maxRetries = DefaultMaxModelErrorRetries
	}
	activePrompt := input.Prompt
	activeHistory := input.History
	for attemptIndex := 0; ; attemptIndex++ {
		result, attemptErr := attempt(ctx, ModelRequest{
			Prompt:  activePrompt,
			History: activeHistory,
		})
		if attemptErr == nil {
			contextWindow := input.ContextWindow
			if contextWindow <= 0 && result.Completed.ContextWindow > 0 {
				contextWindow = int64(result.Completed.ContextWindow)
			}
			estimatedInput := EstimatePromptTokens(activePrompt.System, activeHistory, activePrompt.RuntimeReminder)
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
				History:                  activeHistory,
			})
			if postErr != nil {
				return ModelExecutionOutcome{}, postErr
			}
			return ModelExecutionOutcome{
				Completed:    result.Completed,
				PostModel:    postDecision,
				Attempts:     attemptIndex + 1,
				FinalPrompt:  activePrompt,
				FinalHistory: activeHistory,
			}, nil
		}
		if ctx.Err() != nil || attemptIndex >= maxRetries {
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
	}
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
