package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction/imageoffload"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/fantasyadapter"
)

type workerModelBlock struct {
	index     int
	thinking  bool
	previewed bool
	text      strings.Builder
}

type workerBlockKey struct {
	id       string
	thinking bool
}

type workerModelStream struct {
	emit      func(codesessions.HarnessModelFrame) error
	blocks    map[int]*workerModelBlock
	keys      map[workerBlockKey]*workerModelBlock
	textOrder []int
	emitted   bool
}

func (s *workerModelStream) observe(kind, id, delta string) error {
	rawIndex, err := strconv.Atoi(id)
	if err != nil || rawIndex < 0 || rawIndex >= 4096 {
		return errors.New("model stream has an invalid block index")
	}
	thinking := kind != codesessions.HarnessTextDelta
	if s.blocks == nil {
		s.blocks = make(map[int]*workerModelBlock)
	}
	if s.keys == nil {
		s.keys = make(map[workerBlockKey]*workerModelBlock)
	}
	key := workerBlockKey{id: id, thinking: thinking}
	block := s.keys[key]
	if block == nil {
		index := rawIndex
		for s.blocks[index] != nil {
			index++
			if index >= 4096 {
				return errors.New("model stream has an invalid block index")
			}
		}
		block = &workerModelBlock{index: index, thinking: thinking}
		s.blocks[index] = block
		s.keys[key] = block
	}
	frame := codesessions.HarnessModelFrame{Type: kind, Index: block.index}
	if kind == codesessions.HarnessTextDelta {
		if delta != "" && !block.previewed {
			block.previewed = true
			s.textOrder = append(s.textOrder, block.index)
		}
		block.text.WriteString(delta)
		frame.Text = delta
	}
	if s.emit == nil {
		return nil
	}
	s.emitted = true
	return s.emit(frame)
}

func (s *workerModelStream) assistantMessage(base cloudharness.AssistantMessage) cloudharness.AssistantMessage {
	out := cloudharness.AssistantMessage{
		Reasoning: slices.Clone(base.Reasoning),
		Calls:     slices.Clone(base.Calls),
	}
	if len(s.blocks) == 0 {
		out.Text = base.Text
		return out
	}
	var texts []string
	seen := make(map[int]struct{}, len(s.textOrder))
	for _, idx := range s.textOrder {
		block := s.blocks[idx]
		if block != nil && !block.thinking && block.text.Len() > 0 {
			texts = append(texts, block.text.String())
			seen[idx] = struct{}{}
		}
	}
	var remaining []int
	for idx, block := range s.blocks {
		if _, ok := seen[idx]; !ok && block != nil && !block.thinking && block.text.Len() > 0 {
			remaining = append(remaining, idx)
		}
	}
	slices.Sort(remaining)
	for _, idx := range remaining {
		texts = append(texts, s.blocks[idx].text.String())
	}
	if len(texts) == 0 {
		out.Text = base.Text
		return out
	}
	separator := "\n"
	if len(out.Calls) > 0 {
		separator = ""
	}
	out.Text = strings.Join(texts, separator)
	return out
}

func (s *workerModelStream) prepareFinal(final codesessions.HarnessModelFinal) codesessions.HarnessModelFinal {
	if final.Facts.ErrorType == "" && final.Next != codesessions.HarnessModelCompacted {
		for _, block := range s.blocks {
			final.Blocks = append(final.Blocks, codesessions.HarnessModelBlock{
				Index:    block.index,
				Thinking: block.thinking,
				Text:     block.text.String(),
			})
		}
		slices.SortFunc(final.Blocks, func(a, b codesessions.HarnessModelBlock) int { return a.Index - b.Index })
	}
	return final
}

func (s *workerModelStream) buildCommitFinal(
	facts codesessions.HarnessModelFacts,
	transition cloudharness.Transition,
	injected []codesessions.HarnessInjectedMessage,
	compact bool,
	preCompactionTokens int64,
) (codesessions.HarnessModelFinal, error) {
	final := codesessions.HarnessModelFinal{
		Facts:               facts,
		InjectedMessages:    injected,
		Compact:             compact,
		PreCompactionTokens: preCompactionTokens,
	}
	if len(transition.Messages) > 0 {
		if assistant, ok := transition.Messages[0].(cloudharness.AssistantMessage); ok {
			final.Reasoning = assistant.Reasoning
		}
	}
	switch work := transition.Pending.(type) {
	case nil:
		final.Next = codesessions.HarnessModelDone
	case cloudharness.ToolWork:
		final.Calls, final.Next = work.Calls, codesessions.HarnessModelTool
	case cloudharness.UserChoiceWork:
		final.Calls, final.Next = work.Calls, codesessions.HarnessModelUserChoice
	default:
		return codesessions.HarnessModelFinal{}, fmt.Errorf("unsupported model transition to %T", transition.Pending)
	}
	return s.prepareFinal(final), nil
}

type modelStepRequest struct {
	pipeline     *cloudharness.StepPipeline
	claim        db.HarnessTurnClaim
	config       modelConfig
	prompt       cloudharness.AssembledPrompt
	skipPrepare  bool
	toolStep     *cloudharness.ToolStep
	tools        []fantasy.Tool
	history      []cloudharness.Message
	inputs       []cloudharness.StepInput
	injected     []codesessions.HarnessInjectedMessage
	hasMessageID func(ctx context.Context, id string) (bool, error)
}

func (w *Worker) runModelStream(
	ctx context.Context,
	claim db.HarnessTurnClaim,
	config modelConfig,
	tools []fantasy.Tool,
	history []cloudharness.Message,
	inputs []cloudharness.StepInput,
	injected []codesessions.HarnessInjectedMessage,
) error {
	_, _, err := w.runModelStreamWithResult(ctx, claim, config, tools, history, inputs, injected)
	return err
}

func (w *Worker) runModelStreamWithResult(
	ctx context.Context,
	claim db.HarnessTurnClaim,
	config modelConfig,
	tools []fantasy.Tool,
	history []cloudharness.Message,
	inputs []cloudharness.StepInput,
	injected []codesessions.HarnessInjectedMessage,
) (cloudharness.AssistantMessage, bool, error) {
	threadID := cloudharness.ThreadID(claim.Lease.Ref.EffectiveThreadUUID())
	prompt, err := w.assemblePrompt(ctx, threadID, config, false)
	if err != nil {
		return cloudharness.AssistantMessage{}, false, err
	}
	return w.runModelStep(ctx, modelStepRequest{
		claim:       claim,
		config:      config,
		prompt:      prompt,
		skipPrepare: true,
		tools:       tools,
		history:     history,
		inputs:      inputs,
		injected:    injected,
	})
}

func (w *Worker) runModelStep(ctx context.Context, req modelStepRequest) (cloudharness.AssistantMessage, bool, error) {
	pipeline := req.pipeline
	if pipeline == nil {
		var err error
		pipeline, err = w.stepPipeline()
		if err != nil {
			return cloudharness.AssistantMessage{}, false, err
		}
	}
	if _, ok := stepScopeFromContext(ctx); !ok {
		ctx = withStepScope(ctx, stepScope{
			claim: req.claim,
			model: req.config,
		})
	}
	var direct *directModelRun
	defer func() {
		if direct != nil {
			direct.closeIfUnfinished(ctx)
		}
	}()

	threadID := cloudharness.ThreadID(req.claim.Lease.Ref.EffectiveThreadUUID())
	var stream workerModelStream
	var facts codesessions.HarnessModelFacts
	attempted, commitAttempted, committed := false, false, false

	outcome, stepErr := pipeline.RunModelStep(ctx, cloudharness.ModelStepInput{
		ThreadID:                 threadID,
		Provider:                 req.config.providerSlug(),
		ModelID:                  req.config.id,
		APIBackend:               req.config.apiBackend,
		Effort:                   req.config.effort,
		ContextWindow:            req.config.contextWindow,
		ReservedCompletionTokens: req.config.maxOutputTokens,
		Tools:                    req.toolStep.Schemas(),
		PromptInput: cloudharness.PromptAssembleInput{
			ThreadID: threadID,
			ModelID:  req.config.id,
			Tools:    req.toolStep,
		},
		Prompt:      req.prompt,
		SkipPrepare: req.skipPrepare,
		Inputs:      req.inputs,
		History:     req.history,
		ModelPolicy: codesessions.HarnessModelWork(req.claim.Subagent != nil),
	}, cloudharness.ModelStepHooks{
		HasMessageID: req.hasMessageID,
		OnModelStart: func(context.Context) error {
			var openErr error
			direct, openErr = w.beginDirectCall(req.claim, req.config, false)
			return openErr
		},
		Attempt: func(attemptCtx context.Context, modelReq cloudharness.ModelRequest) (cloudharness.ModelAttemptResult, error) {
			attempted = true
			stream = workerModelStream{
				emit: func(frame codesessions.HarnessModelFrame) error {
					return direct.applyFrame(attemptCtx, frame)
				},
			}
			result, attemptFacts, attemptErr := w.executeModelAttempt(attemptCtx, req.claim.Lease.Ref, direct, req.config, modelReq.Prompt, req.tools, modelReq.History, &stream)
			facts = attemptFacts
			if attemptErr != nil {
				return cloudharness.ModelAttemptResult{
					ErrorType: attemptFacts.ErrorType,
					Streamed:  stream.emitted,
				}, attemptErr
			}
			result.Message = stream.assistantMessage(result.Message)
			result.Usage = effectiveUsage(facts.Usage, result.Usage)
			return cloudharness.ModelAttemptResult{
				Completed: result,
				Streamed:  stream.emitted,
			}, nil
		},
		Commit: func(commitCtx context.Context, commit cloudharness.ModelStepCommit) error {
			commitAttempted = true
			final, buildErr := stream.buildCommitFinal(
				facts,
				commit.Transition,
				mergeInjectedMessages(req.injected, commit.Injected),
				commit.PostModel.RequestCompaction,
				commit.PostModel.PreCompactionTokens,
			)
			if buildErr != nil {
				return buildErr
			}
			final.TokenAnchor = w.currentTokenAnchor(threadID)
			if err := direct.finish(commitCtx, final); err != nil {
				return err
			}
			committed = true
			return nil
		},
		OnContinue: func(continueCtx context.Context, messages []cloudharness.InjectedMessage) error {
			if w.turnContinuation == nil {
				return nil
			}
			return w.turnContinuation(continueCtx, req.claim, messages)
		},
	})

	var finishErr error
	if !commitAttempted && attempted && direct.opened() && ctx.Err() == nil {
		if facts.ErrorType == "" {
			facts.ErrorType = "invalid_response"
		}
		finishErr = direct.finish(ctx, codesessions.HarnessModelFinal{Facts: facts})
	}
	if err := errors.Join(stepErr, finishErr); err != nil {
		if committed {
			return outcome.Completed.Message, true, fmt.Errorf("harness turn stopping: %w", err)
		}
		return cloudharness.AssistantMessage{}, false, fmt.Errorf("harness model stream: %w", err)
	}
	return outcome.Completed.Message, committed, nil
}

func mergeInjectedMessages(base []codesessions.HarnessInjectedMessage, added []cloudharness.InjectedMessage) []codesessions.HarnessInjectedMessage {
	if len(added) == 0 {
		return base
	}
	out := make([]codesessions.HarnessInjectedMessage, 0, len(base)+len(added))
	out = append(out, base...)
	for _, item := range added {
		out = append(out, codesessions.HarnessInjectedMessage{
			ID:     item.ID,
			Text:   item.Message.Text,
			Source: item.Message.Source,
		})
	}
	return out
}

func (w *Worker) executeModelAttempt(
	ctx context.Context,
	ref db.HarnessTurnRef,
	direct *directModelRun,
	config modelConfig,
	prompt cloudharness.AssembledPrompt,
	tools []fantasy.Tool,
	history []cloudharness.Message,
	stream *workerModelStream,
) (cloudharness.ModelCompleted, codesessions.HarnessModelFacts, error) {
	var outboundHistory []cloudharness.Message
	if !modelSupportsImages(config) {
		outboundHistory = imageoffload.ProjectTextOnlyImages(history, "")
	} else {
		if err := checkImageRequestBudget(config, prompt, history); err != nil {
			return cloudharness.ModelCompleted{}, codesessions.HarnessModelFacts{}, err
		}
		var err error
		outboundHistory, err = w.resolveHistoryMedia(ctx, ref.WorkspaceUUID, ref.SessionUUID, history)
		if err != nil {
			return cloudharness.ModelCompleted{}, codesessions.HarnessModelFacts{}, err
		}
	}
	model, err := w.modelWithPrompt(ctx, config, prompt, tools, direct.client)
	if err != nil {
		return cloudharness.ModelCompleted{}, codesessions.HarnessModelFacts{}, err
	}
	model = model.WithStreamCallbacks(fantasyadapter.StreamCallbacks{
		OnTextDelta: func(id, text string) error {
			return stream.observe(codesessions.HarnessTextDelta, id, text)
		},
		OnReasoningStart: func(id string, _ fantasy.ReasoningContent) error {
			return stream.observe(codesessions.HarnessThinkingStart, id, "")
		},
		OnReasoningEnd: func(id string, _ fantasy.ReasoningContent) error {
			return stream.observe(codesessions.HarnessThinkingEnd, id, "")
		},
	})
	result, modelErr := model.Complete(ctx, outboundHistory)
	facts, hasFacts := direct.facts()
	if !hasFacts {
		facts = codesessions.HarnessModelFacts{
			EndedAt:   time.Now().UTC().Truncate(time.Microsecond),
			ErrorType: "incomplete_response",
		}
	}
	if modelErr != nil {
		if isRequestBodyTooLargeError(modelErr) && countRetainedHistoryImages(history) > 0 {
			return cloudharness.ModelCompleted{}, facts, &imageoffload.RequiredError{
				Message:       modelErr.Error(),
				OffloadImages: 1,
			}
		}
		return cloudharness.ModelCompleted{}, facts, modelErr
	}
	if !hasFacts {
		return cloudharness.ModelCompleted{}, facts, errors.New("model upstream did not return completion facts")
	}
	if facts.ErrorType != "" {
		return cloudharness.ModelCompleted{}, facts, fmt.Errorf("model gateway reported %s", facts.ErrorType)
	}
	return result, facts, nil
}

func effectiveUsage(facts codesessions.ModelRequestUsage, stream *cloudharness.Usage) *cloudharness.Usage {
	if usage := usageFromModelFacts(facts); usage != nil {
		return usage
	}
	return stream
}
