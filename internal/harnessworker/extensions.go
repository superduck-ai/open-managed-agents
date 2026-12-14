package harnessworker

import (
	"context"
	"slices"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	compactionbasic "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/basic"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
	llmretry "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm/retry"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/promptctx"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/systemprompt"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/timecontext"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	mcpInstructionsExtensionName = "mcp-instructions"

	omaPlatformSectionName     = "oma:platform"
	omaEnvironmentSectionName  = "oma:environment"
	omaInstructionsSectionName = "oma:instructions"
	omaSessionSectionName      = "oma:session"

	skillsPreStepPriority = 100
	mcpPreStepPriority    = 200
	llmRetryPriority      = 300
)

type TurnContinuationHandler func(ctx context.Context, claim db.HarnessTurnClaim, messages []cloudharness.InjectedMessage) error

type stepScopeKey struct{}

type stepScope struct {
	session         db.Session
	claim           db.HarnessTurnClaim
	token           string
	model           modelConfig
	summaryUpTo     *int64
	summaryStore    compactionSummaryStore
	offloadStore    imageOffloadStateStore
	toolPruneStore  toolPruneStateStore
	loadedSeqs      []int64
	mcpResolved     bool
	mcpInstructions []sessioncontract.HarnessMCPServerInstruction
}

func withStepScope(ctx context.Context, scope stepScope) context.Context {
	return context.WithValue(ctx, stepScopeKey{}, scope)
}

func stepScopeFromContext(ctx context.Context) (stepScope, bool) {
	scope, ok := ctx.Value(stepScopeKey{}).(stepScope)
	return scope, ok
}

func toCloudInjectedMessages(items []codesessions.HarnessInjectedMessage) []cloudharness.InjectedMessage {
	converted := make([]cloudharness.InjectedMessage, 0, len(items))
	for _, item := range items {
		converted = append(converted, cloudharness.InjectedMessage{
			ID: item.ID,
			Message: cloudharness.UserMessage{
				Text:   item.Text,
				Source: item.Source,
			},
		})
	}
	return converted
}

func (w *Worker) defaultExtensions(rt *workerCompactionRuntime) ([]cloudharness.Extension, error) {
	skillExt, err := w.newSkillExtension()
	if err != nil {
		return nil, err
	}
	exts := []cloudharness.Extension{
		systemprompt.New(systemprompt.Config{
			ToolOrder:             systemprompt.DefaultSandboxToolOrder(),
			PersistRuntimeContext: true,
			Sections: []cloudharness.PromptSection{
				{
					Name:  omaPlatformSectionName,
					Order: systemprompt.OrderPlatform,
					Render: func(ctx context.Context, _ cloudharness.PromptAssembleInput) (string, error) {
						scope, ok := stepScopeFromContext(ctx)
						if !ok {
							return "", nil
						}
						return scope.model.promptLayers.Platform, nil
					},
				},
				{
					Name:  promptctx.BasePromptSectionName,
					Order: promptctx.BasePromptSectionOrder,
					Render: func(ctx context.Context, _ cloudharness.PromptAssembleInput) (string, error) {
						scope, ok := stepScopeFromContext(ctx)
						if !ok || !scope.model.promptLayers.IsEmpty() {
							return "", nil
						}
						return scope.model.prompt, nil
					},
				},
				{
					Name:  omaEnvironmentSectionName,
					Order: systemprompt.OrderEnvironment,
					Render: func(ctx context.Context, _ cloudharness.PromptAssembleInput) (string, error) {
						scope, ok := stepScopeFromContext(ctx)
						if !ok {
							return "", nil
						}
						return scope.model.promptLayers.Environment, nil
					},
				},
				{
					Name:  omaInstructionsSectionName,
					Order: systemprompt.OrderAgentInstructions,
					Render: func(ctx context.Context, _ cloudharness.PromptAssembleInput) (string, error) {
						scope, ok := stepScopeFromContext(ctx)
						if !ok {
							return "", nil
						}
						return scope.model.promptLayers.Instructions, nil
					},
				},
				{
					Name:  omaSessionSectionName,
					Order: systemprompt.OrderSessionContext,
					Render: func(ctx context.Context, _ cloudharness.PromptAssembleInput) (string, error) {
						scope, ok := stepScopeFromContext(ctx)
						if !ok {
							return "", nil
						}
						return scope.model.promptLayers.Session, nil
					},
				},
			},
		}),
		timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      w.now,
			ResolveStep: func(ctx context.Context, req cloudharness.PreStepRequest) timecontext.StepMetadata {
				scope, ok := stepScopeFromContext(ctx)
				if !ok {
					return timecontext.StepMetadata{}
				}
				meta := timecontext.StepMetadata{
					Turn:                scope.claim.TurnNumber,
					Step:                scope.claim.StepNumber,
					Now:                 scope.claim.Watermark.ServerNow,
					PreviousMessageTime: scope.claim.Watermark.LatestMessageAt,
				}
				if baseID := skillInjectionBaseID(scope.claim, req.Inputs); baseID != "" {
					meta.MessageID = baseID + ":time-context"
				}
				return meta
			},
		}),
		skillExt,
		promptctx.NewPreStepInjectorExtension(mcpInstructionsExtensionName, mcpPreStepPriority, func(ctx context.Context, req cloudharness.PreStepRequest) ([]cloudharness.InjectedMessage, error) {
			scope, ok := stepScopeFromContext(ctx)
			if !ok || !scope.mcpResolved {
				return nil, nil
			}
			return toCloudInjectedMessages(prepareMCPInstructionInjections(scope.claim, req.History, req.Inputs, scope.mcpInstructions)), nil
		}),
	}
	if rt != nil && rt.tokenMeter != nil {
		exts = append(exts, rt.tokenMeter)
	}
	if rt != nil && rt.imageOffload != nil {
		exts = append(exts, rt.imageOffload)
	}
	if rt != nil && rt.toolPrune != nil {
		exts = append(exts, rt.toolPrune)
	}
	if rt != nil && rt.basic != nil {
		exts = append(exts, rt.basic)
	}
	retryExt, err := w.newLLMRetryExtension()
	if err != nil {
		return nil, err
	}
	exts = append(exts, retryExt)
	return exts, nil
}

func (w *Worker) newLLMRetryExtension() (*llmretry.Extension, error) {
	var policy *llm.RetryPolicy
	if w != nil {
		policy = w.llmRetryPolicy
	}
	return llmretry.New(llmretry.Options{
		Priority:       llmRetryPriority,
		Policy:         policy,
		InlineMaxDelay: w.effectiveLLMRetryInlineMaxDelay(),
		LoadState: func(ctx context.Context, _ cloudharness.ThreadID) (llmretry.RetryState, bool) {
			scope, ok := stepScopeFromContext(ctx)
			if !ok || scope.claim.LLMRetry == nil {
				return llmretry.RetryState{}, false
			}
			return llmretry.RetryState{
				Provider:  scope.claim.LLMRetry.Provider,
				PolicyKey: scope.claim.LLMRetry.PolicyKey,
				RetryID:   scope.claim.LLMRetry.RetryID,
				Retry:     scope.claim.LLMRetry.Retry,
			}, true
		},
		SaveState: func(ctx context.Context, _ cloudharness.ThreadID, state llmretry.RetryState) error {
			scope, ok := stepScopeFromContext(ctx)
			if !ok || w == nil || w.database == nil || scope.claim.Lease.Epoch == 0 {
				return nil
			}
			return w.database.SaveHarnessLLMRetry(ctx, scope.claim.Lease, db.HarnessLLMRetryState{
				TurnUUID:   scope.claim.Lease.Ref.UUID,
				TaskUUID:   scope.claim.Task.UUID,
				StepNumber: scope.claim.StepNumber,
				Provider:   state.Provider,
				PolicyKey:  state.PolicyKey,
				RetryID:    state.RetryID,
				Retry:      state.Retry,
			})
		},
		OnRetryScheduled: func(ctx context.Context, event llmretry.RetryEvent) {
			if w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, "harness model request retry scheduled",
					"thread_id", string(event.ThreadID),
					"provider", event.Provider,
					"model", event.ModelID,
					"retry_id", event.RetryID,
					"retry", event.Retry,
					"max_retries", event.MaxRetries,
					"delay_ms", event.Delay.Milliseconds(),
					"error_code", string(event.Failure.Code),
					"http_status", event.Failure.Status,
					"request_id", event.Failure.RequestID,
				)
			}
		},
		OnRetryStarted: func(ctx context.Context, event llmretry.RetryEvent) {
			if w != nil && w.logger != nil {
				w.logger.InfoContext(ctx, "harness model request retry started",
					"thread_id", string(event.ThreadID),
					"provider", event.Provider,
					"model", event.ModelID,
					"retry_id", event.RetryID,
					"retry", event.Retry,
				)
			}
		},
		OnDownstreamError: func(ctx context.Context, req cloudharness.ModelErrorRequest, downstreamErr error) {
			if w != nil && w.logger != nil {
				w.logger.WarnContext(ctx, "harness model recovery downstream error",
					"thread_id", string(req.ThreadID),
					"provider", req.Provider,
					"model", req.ModelID,
					"error", downstreamErr,
				)
			}
		},
	})
}

func (w *Worker) buildStepPipeline(extra ...cloudharness.Extension) (*cloudharness.StepPipeline, *workerCompactionRuntime, error) {
	rt, err := w.newCompactionRuntime()
	if err != nil {
		return nil, nil, err
	}
	defaults, err := w.defaultExtensions(rt)
	if err != nil {
		return nil, nil, err
	}
	builder := cloudharness.NewExtensionBuilder().Use(defaults...)
	if len(extra) > 0 {
		builder.Use(extra...)
	}
	pipeline, err := builder.Build()
	if err != nil {
		return nil, nil, err
	}
	return pipeline, rt, nil
}

func (w *Worker) rebuildStepPipeline(extra ...cloudharness.Extension) (*Worker, error) {
	pipeline, rt, err := w.buildStepPipeline(extra...)
	if err != nil {
		return nil, err
	}
	w.pipeline = pipeline
	w.compaction = rt
	return w, nil
}

func (w *Worker) WithCompactionConfig(cfg compactionbasic.Config) (*Worker, error) {
	copied := cfg
	w.compactionConfig = &copied
	return w.rebuildStepPipeline()
}

func (w *Worker) WithLLMRetryPolicy(policy llm.RetryPolicy) (*Worker, error) {
	copied := policy
	copied.RetryableCodes = slices.Clone(policy.RetryableCodes)
	w.llmRetryPolicy = &copied
	return w.rebuildStepPipeline()
}

func (w *Worker) WithLLMRetryInlineMaxDelay(delay time.Duration) (*Worker, error) {
	copied := delay
	w.llmRetryInlineMaxDelay = &copied
	return w.rebuildStepPipeline()
}

func (w *Worker) WithExtensions(extra ...cloudharness.Extension) (*Worker, error) {
	return w.rebuildStepPipeline(extra...)
}

func (w *Worker) WithStepPipeline(pipeline *cloudharness.StepPipeline) *Worker {
	w.pipeline = pipeline
	return w
}

func (w *Worker) WithTurnContinuationHandler(handler TurnContinuationHandler) *Worker {
	w.turnContinuation = handler
	return w
}

func (w *Worker) stepPipeline() (*cloudharness.StepPipeline, error) {
	if w.pipeline != nil {
		return w.pipeline, nil
	}
	pipeline, rt, err := w.buildStepPipeline()
	if err != nil {
		return nil, err
	}
	w.pipeline = pipeline
	w.compaction = rt
	return pipeline, nil
}

func (w *Worker) assemblePrompt(ctx context.Context, threadID cloudharness.ThreadID, config modelConfig, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	return w.assemblePromptWithTools(ctx, threadID, config, nil, suppressOptionalContext)
}

func (w *Worker) assemblePromptWithTools(ctx context.Context, threadID cloudharness.ThreadID, config modelConfig, tools *cloudharness.ToolStep, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	pipeline, err := w.stepPipeline()
	if err != nil {
		return cloudharness.AssembledPrompt{}, err
	}
	if _, ok := stepScopeFromContext(ctx); !ok {
		ctx = withStepScope(ctx, stepScope{model: config})
	}
	return pipeline.AssemblePrompt(ctx, cloudharness.PromptAssembleInput{
		ThreadID:                threadID,
		ModelID:                 config.id,
		SuppressOptionalContext: suppressOptionalContext,
		Tools:                   tools,
	})
}
