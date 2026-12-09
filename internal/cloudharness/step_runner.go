package cloudharness

import (
	"cmp"
	"context"
	"fmt"
)

const DefaultMaxModelErrorRetries = 3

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
	ContextWindow            int64
	ReservedCompletionTokens int64
	PromptInput              PromptAssembleInput
	Inputs                   []StepInput
	History                  []Message
}

type ModelExecutionInput struct {
	ThreadID                 ThreadID
	Provider                 string
	ModelID                  string
	ContextWindow            int64
	ReservedCompletionTokens int64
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
		ContextWindow:            input.ContextWindow,
		ReservedCompletionTokens: input.ReservedCompletionTokens,
		Inputs:                   input.Inputs,
		History:                  input.History,
		Prompt:                   prompt,
	})
	if err != nil {
		return PreStepDecision{}, err
	}
	if decision.Reject {
		return decision, fmt.Errorf("%w: %s", ErrStepRejected, decision.RejectReason)
	}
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
				ThreadID:        input.ThreadID,
				ContextWindow:   contextWindow,
				EstimatedInput:  estimatedInput,
				EstimatedOutput: EstimateAssistantTokens(result.Completed.Message),
				Usage:           result.Completed.Usage,
				Assistant:       result.Completed.Message,
				History:         activeHistory,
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
			Attempt:                  attemptIndex,
			Streamed:                 result.Streamed,
			Error:                    attemptErr,
			ErrorType:                result.ErrorType,
			ContextWindow:            input.ContextWindow,
			ReservedCompletionTokens: input.ReservedCompletionTokens,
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
