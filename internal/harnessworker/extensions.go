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
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/repeatguard"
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

type stepHistorySeqs struct {
	ids            []string
	seqs           []int64
	priorCompacted bool
}

func newStepHistorySeqs(seqs []int64, ids []string, priorCompacted bool) stepHistorySeqs {
	return stepHistorySeqs{
		ids:            slices.Clone(ids),
		seqs:           seqs,
		priorCompacted: priorCompacted,
	}
}

func (h *stepHistorySeqs) messageID(index int) string {
	if index < 0 || index >= len(h.ids) {
		return ""
	}
	return h.ids[index]
}

func (h *stepHistorySeqs) seqAt(index int) (int64, bool) {
	if h == nil || index < 0 || index >= len(h.seqs) {
		return 0, false
	}
	seq := h.seqs[index]
	if seq <= 0 {
		return 0, false
	}
	return seq, true
}

func (h *stepHistorySeqs) hasPriorCompaction() bool {
	return h != nil && h.priorCompacted
}

func (h *stepHistorySeqs) advanceCompaction(endIndex int, compactionID string) bool {
	if h == nil || endIndex < 0 || endIndex >= len(h.seqs) {
		return false
	}
	if endIndex < len(h.ids) {
		h.ids = h.ids[endIndex:]
		h.ids[0] = cloudharness.CheckpointMessageID(compactionID)
	} else {
		h.ids = nil
	}
	h.seqs = h.seqs[endIndex:]
	h.priorCompacted = true
	return true
}

type stepParams struct {
	session         db.Session
	claim           db.HarnessTurnClaim
	model           modelConfig
	loadedIDs       []string
	loadedSeqs      []int64
	priorCompacted  bool
	summaryStore    compactionCommitConfirmer
	offloadStore    imageOffloadStateStore
	toolPruneStore  toolPruneStateStore
	mcpResolved     bool
	mcpInstructions []sessioncontract.HarnessMCPServerInstruction
	stepStateStore  stepStateStore
}

type stepExecution struct {
	worker          *Worker
	params          stepParams
	historySeqs     stepHistorySeqs
	compaction      *workerCompactionRuntime
	pipeline        *cloudharness.StepPipeline
	compactedInStep bool
}

func (s *stepExecution) needsCompactionHeaderReset(history []cloudharness.Message, checkpointSeq int64) bool {
	if s != nil && s.compactedInStep {
		return true
	}
	if checkpointSeq <= 0 {
		return false
	}
	var loadedSeqs []int64
	if s != nil {
		loadedSeqs = s.params.loadedSeqs
	}
	return !hasRequestHeaderAfterSeq(history, loadedSeqs, checkpointSeq)
}

func hasRequestHeaderAfterSeq(history []cloudharness.Message, loadedSeqs []int64, checkpointSeq int64) bool {
	if len(loadedSeqs) == 0 {
		_, found := cloudharness.LatestRequestHeader(history)
		return found
	}
	limit := min(len(history), len(loadedSeqs))
	for i := limit - 1; i >= 0; i-- {
		if _, ok := history[i].(cloudharness.RequestHeader); ok {
			return loadedSeqs[i] > checkpointSeq
		}
	}
	return false
}

func (s *stepExecution) assemblePrompt(ctx context.Context, threadID cloudharness.ThreadID, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	return s.assemblePromptWithTools(ctx, threadID, nil, suppressOptionalContext)
}

func (s *stepExecution) assemblePromptWithTools(ctx context.Context, threadID cloudharness.ThreadID, tools *cloudharness.ToolStep, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	return s.pipeline.AssemblePrompt(ctx, cloudharness.PromptAssembleInput{
		ThreadID:                threadID,
		ModelID:                 s.params.model.id,
		SuppressOptionalContext: suppressOptionalContext,
		Tools:                   tools,
	})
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

func (w *Worker) defaultExtensions(exec *stepExecution) ([]cloudharness.Extension, error) {
	skillExt, err := w.newSkillExtension(exec)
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
					Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
						return exec.params.model.promptLayers.Platform, nil
					},
				},
				{
					Name:  promptctx.BasePromptSectionName,
					Order: promptctx.BasePromptSectionOrder,
					Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
						if !exec.params.model.promptLayers.IsEmpty() {
							return "", nil
						}
						return exec.params.model.prompt, nil
					},
				},
				{
					Name:  omaEnvironmentSectionName,
					Order: systemprompt.OrderEnvironment,
					Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
						return exec.params.model.promptLayers.Environment, nil
					},
				},
				{
					Name:  omaInstructionsSectionName,
					Order: systemprompt.OrderAgentInstructions,
					Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
						return exec.params.model.promptLayers.Instructions, nil
					},
				},
				{
					Name:  omaSessionSectionName,
					Order: systemprompt.OrderSessionContext,
					Render: func(context.Context, cloudharness.PromptAssembleInput) (string, error) {
						return exec.params.model.promptLayers.Session, nil
					},
				},
			},
		}),
		timecontext.NewOMAExtension(timecontext.Config{
			TimeZone: timecontext.DefaultTimeZone,
			Now:      w.now,
			ResolveStep: func(_ context.Context, req cloudharness.PreStepRequest) timecontext.StepMetadata {
				claim := exec.params.claim
				meta := timecontext.StepMetadata{
					Turn:                claim.TurnNumber,
					Step:                claim.StepNumber,
					Now:                 claim.Watermark.ServerNow,
					PreviousMessageTime: claim.Watermark.LatestMessageAt,
				}
				if baseID := skillInjectionBaseID(claim, req.Inputs); baseID != "" {
					meta.MessageID = baseID + ":time-context"
				}
				return meta
			},
		}),
		skillExt,
		repeatguard.New(),
		promptctx.NewPreStepInjectorExtension(mcpInstructionsExtensionName, mcpPreStepPriority, func(_ context.Context, req cloudharness.PreStepRequest) ([]cloudharness.InjectedMessage, error) {
			if !exec.params.mcpResolved {
				return nil, nil
			}
			return toCloudInjectedMessages(prepareMCPInstructionInjections(exec.params.claim, req.History, req.Inputs, exec.params.mcpInstructions)), nil
		}),
	}
	if exec.compaction != nil && exec.compaction.tokenMeter != nil {
		exts = append(exts, exec.compaction.tokenMeter)
	}
	if exec.compaction != nil && exec.compaction.imageOffload != nil {
		exts = append(exts, exec.compaction.imageOffload)
	}
	if exec.compaction != nil && exec.compaction.toolPrune != nil {
		exts = append(exts, exec.compaction.toolPrune)
	}
	if exec.compaction != nil && exec.compaction.basic != nil {
		exts = append(exts, exec.compaction.basic)
	}
	retryExt, err := w.newLLMRetryExtension(exec)
	if err != nil {
		return nil, err
	}
	exts = append(exts, retryExt)
	return exts, nil
}

func (w *Worker) newLLMRetryExtension(exec *stepExecution) (*llmretry.Extension, error) {
	var policy *llm.RetryPolicy
	if w != nil {
		policy = w.llmRetryPolicy
	}
	return llmretry.New(llmretry.Options{
		Priority:       llmRetryPriority,
		Policy:         policy,
		InlineMaxDelay: w.effectiveLLMRetryInlineMaxDelay(),
		LoadState: func(context.Context, cloudharness.ThreadID) (llmretry.RetryState, bool) {
			if exec.params.claim.LLMRetry == nil {
				return llmretry.RetryState{}, false
			}
			retry := exec.params.claim.LLMRetry
			return llmretry.RetryState{
				Provider:  retry.Provider,
				PolicyKey: retry.PolicyKey,
				RetryID:   retry.RetryID,
				Retry:     retry.Retry,
			}, true
		},
		SaveState: func(ctx context.Context, _ cloudharness.ThreadID, state llmretry.RetryState) error {
			if w == nil || w.database == nil || exec.params.claim.Lease.Epoch == 0 {
				return nil
			}
			return w.database.SaveHarnessLLMRetry(ctx, exec.params.claim.Lease, db.HarnessLLMRetryState{
				TurnUUID:   exec.params.claim.Lease.Ref.UUID,
				TaskUUID:   exec.params.claim.Task.UUID,
				StepNumber: exec.params.claim.StepNumber,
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

func (w *Worker) buildStepPipelineFor(exec *stepExecution, extra []cloudharness.Extension) (*cloudharness.StepPipeline, error) {
	defaults, err := w.defaultExtensions(exec)
	if err != nil {
		return nil, err
	}
	builder := cloudharness.NewExtensionBuilder().Use(defaults...)
	if len(extra) > 0 {
		builder.Use(extra...)
	}
	return builder.Build()
}

func (w *Worker) newStepExecution(ctx context.Context, params stepParams) (*stepExecution, error) {
	exec := &stepExecution{
		worker:      w,
		params:      params,
		historySeqs: newStepHistorySeqs(params.loadedSeqs, params.loadedIDs, params.priorCompacted),
	}
	rt, err := w.newCompactionRuntime(exec)
	if err != nil {
		return nil, err
	}
	exec.compaction = rt
	if threadID := cloudharness.ThreadID(params.claim.Lease.Ref.EffectiveThreadUUID()); threadID != "" {
		exec.hydrateTokenAnchor(ctx, threadID)
	}
	if w != nil && w.customPipeline != nil {
		exec.pipeline = w.customPipeline
		return exec, nil
	}
	var extra []cloudharness.Extension
	if w != nil {
		extra = w.extraExtensions
	}
	pipeline, err := w.buildStepPipelineFor(exec, extra)
	if err != nil {
		return nil, err
	}
	exec.pipeline = pipeline
	return exec, nil
}

func (w *Worker) validateExtensionsWith(extra []cloudharness.Extension) (*cloudharness.StepPipeline, error) {
	exec := &stepExecution{worker: w}
	rt, err := w.newCompactionRuntime(exec)
	if err != nil {
		return nil, err
	}
	exec.compaction = rt
	return w.buildStepPipelineFor(exec, extra)
}

func (w *Worker) WithCompactionConfig(cfg compactionbasic.Config) (*Worker, error) {
	copied := cfg
	prev := w.compactionConfig
	w.compactionConfig = &copied
	pipeline, err := w.validateExtensionsWith(w.extraExtensions)
	if err != nil {
		w.compactionConfig = prev
		return nil, err
	}
	if w.customPipeline == nil {
		w.coreTools = pipeline.Tools()
	}
	return w, nil
}

func (w *Worker) WithLLMRetryPolicy(policy llm.RetryPolicy) (*Worker, error) {
	copied := policy
	copied.RetryableCodes = slices.Clone(policy.RetryableCodes)
	prev := w.llmRetryPolicy
	w.llmRetryPolicy = &copied
	pipeline, err := w.validateExtensionsWith(w.extraExtensions)
	if err != nil {
		w.llmRetryPolicy = prev
		return nil, err
	}
	if w.customPipeline == nil {
		w.coreTools = pipeline.Tools()
	}
	return w, nil
}

func (w *Worker) WithLLMRetryInlineMaxDelay(delay time.Duration) (*Worker, error) {
	copied := delay
	prev := w.llmRetryInlineMaxDelay
	w.llmRetryInlineMaxDelay = &copied
	pipeline, err := w.validateExtensionsWith(w.extraExtensions)
	if err != nil {
		w.llmRetryInlineMaxDelay = prev
		return nil, err
	}
	if w.customPipeline == nil {
		w.coreTools = pipeline.Tools()
	}
	return w, nil
}

func (w *Worker) WithExtensions(extra ...cloudharness.Extension) (*Worker, error) {
	pipeline, err := w.validateExtensionsWith(extra)
	if err != nil {
		return nil, err
	}
	w.extraExtensions = slices.Clone(extra)
	if w.customPipeline == nil {
		w.coreTools = pipeline.Tools()
	}
	return w, nil
}

func (w *Worker) WithStepPipeline(pipeline *cloudharness.StepPipeline) *Worker {
	w.customPipeline = pipeline
	if pipeline != nil {
		w.coreTools = pipeline.Tools()
	} else {
		w.coreTools = nil
	}
	return w
}

func (w *Worker) WithTurnContinuationHandler(handler TurnContinuationHandler) *Worker {
	w.turnContinuation = handler
	return w
}

func (w *Worker) baseToolRegistry() (*cloudharness.ToolRegistry, error) {
	if w == nil {
		return nil, nil
	}
	if w.coreTools != nil {
		return w.coreTools, nil
	}
	if w.customPipeline != nil {
		w.coreTools = w.customPipeline.Tools()
		return w.coreTools, nil
	}
	pipeline, err := w.validateExtensionsWith(w.extraExtensions)
	if err != nil {
		return nil, err
	}
	w.coreTools = pipeline.Tools()
	return w.coreTools, nil
}

func (w *Worker) assemblePrompt(ctx context.Context, threadID cloudharness.ThreadID, config modelConfig, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	return w.assemblePromptWithTools(ctx, threadID, config, nil, suppressOptionalContext)
}

func (w *Worker) assemblePromptWithTools(ctx context.Context, threadID cloudharness.ThreadID, config modelConfig, tools *cloudharness.ToolStep, suppressOptionalContext bool) (cloudharness.AssembledPrompt, error) {
	exec, err := w.newStepExecution(ctx, stepParams{model: config})
	if err != nil {
		return cloudharness.AssembledPrompt{}, err
	}
	return exec.assemblePromptWithTools(ctx, threadID, tools, suppressOptionalContext)
}
