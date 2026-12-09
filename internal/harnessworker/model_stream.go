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
	return w.runModelStreamWithPrompt(ctx, claim, config, prompt, tools, history, inputs, injected)
}

func (w *Worker) runModelStreamWithPrompt(
	ctx context.Context,
	claim db.HarnessTurnClaim,
	config modelConfig,
	prompt cloudharness.AssembledPrompt,
	tools []fantasy.Tool,
	history []cloudharness.Message,
	inputs []cloudharness.StepInput,
	injected []codesessions.HarnessInjectedMessage,
) (cloudharness.AssistantMessage, bool, error) {
	pipeline, err := w.stepPipeline()
	if err != nil {
		return cloudharness.AssistantMessage{}, false, err
	}
	direct, err := w.beginDirectCall(claim, config, false)
	if err != nil {
		return cloudharness.AssistantMessage{}, false, err
	}
	defer direct.closeIfUnfinished(ctx)

	threadID := cloudharness.ThreadID(claim.Lease.Ref.EffectiveThreadUUID())
	var stream workerModelStream
	var facts codesessions.HarnessModelFacts
	var completedMsg cloudharness.AssistantMessage
	var completedUsage *cloudharness.Usage
	var compact bool
	var preCompactionTokens int64
	attempted, finalized := false, false

	task := cloudharness.ClaimedTask{
		ModelPolicy: codesessions.HarnessModelWork(claim.Subagent != nil),
		CompleteModel: func(runCtx context.Context) (cloudharness.ModelCompleted, error) {
			outcome, execErr := pipeline.ExecuteModel(runCtx, cloudharness.ModelExecutionInput{
				ThreadID:                 threadID,
				Provider:                 config.providerSlug(),
				ModelID:                  config.id,
				ContextWindow:            config.contextWindow,
				ReservedCompletionTokens: config.maxOutputTokens,
				Prompt:                   prompt,
				History:                  history,
			}, func(attemptCtx context.Context, req cloudharness.ModelRequest) (cloudharness.ModelAttemptResult, error) {
				attempted = true
				stream = workerModelStream{
					emit: func(frame codesessions.HarnessModelFrame) error {
						return direct.applyFrame(attemptCtx, frame)
					},
				}
				result, attemptFacts, attemptErr := w.executeModelAttempt(attemptCtx, direct, config, req.Prompt, tools, req.History, &stream)
				facts = attemptFacts
				if attemptErr != nil {
					return cloudharness.ModelAttemptResult{
						ErrorType: attemptFacts.ErrorType,
						Streamed:  stream.emitted,
					}, attemptErr
				}
				completedMsg = stream.assistantMessage(result.Message)
				result.Usage = effectiveUsage(facts.Usage, result.Usage)
				completedUsage = result.Usage
				return cloudharness.ModelAttemptResult{
					Completed: result,
					Streamed:  stream.emitted,
				}, nil
			})
			if execErr != nil {
				return cloudharness.ModelCompleted{}, execErr
			}
			compact = outcome.PostModel.RequestCompaction
			preCompactionTokens = outcome.PostModel.PreCompactionTokens
			return outcome.Completed, nil
		},
		CommitModel: func(commitCtx context.Context, transition cloudharness.Transition) error {
			finalized = true
			final, buildErr := stream.buildCommitFinal(facts, transition, injected, compact, preCompactionTokens)
			if buildErr != nil {
				return buildErr
			}
			return direct.finish(commitCtx, final)
		},
	}
	applyToolContinuationWork(&task, inputs)

	stepErr := stepClaimedTask(ctx, task, inputs...)
	var finishErr error
	if !finalized && attempted && direct.opened() && ctx.Err() == nil {
		if facts.ErrorType == "" {
			facts.ErrorType = "invalid_response"
		}
		finishErr = direct.finish(ctx, codesessions.HarnessModelFinal{Facts: facts})
	}
	if err := errors.Join(stepErr, finishErr); err != nil {
		return cloudharness.AssistantMessage{}, false, fmt.Errorf("harness model stream: %w", err)
	}
	if finalized && len(completedMsg.Calls) == 0 {
		if err := w.runTurnStopping(ctx, pipeline, claim, threadID, completedMsg, history, completedUsage); err != nil {
			return completedMsg, finalized, fmt.Errorf("harness turn stopping: %w", err)
		}
	}
	return completedMsg, finalized, nil
}

func (w *Worker) runTurnStopping(
	ctx context.Context,
	pipeline *cloudharness.StepPipeline,
	claim db.HarnessTurnClaim,
	threadID cloudharness.ThreadID,
	assistant cloudharness.AssistantMessage,
	history []cloudharness.Message,
	usage *cloudharness.Usage,
) error {
	fullHistory := append(slices.Clone(history), assistant)
	decision, err := pipeline.CheckTurnStopping(ctx, cloudharness.TurnStoppingInput{
		ThreadID:  threadID,
		Assistant: assistant,
		History:   fullHistory,
		Usage:     usage,
	})
	if err != nil {
		return err
	}
	if len(decision.ContinueMessages) > 0 && w.turnContinuation != nil {
		return w.turnContinuation(ctx, claim, decision.ContinueMessages)
	}
	return nil
}

func (w *Worker) executeModelAttempt(
	ctx context.Context,
	direct *directModelRun,
	config modelConfig,
	prompt cloudharness.AssembledPrompt,
	tools []fantasy.Tool,
	history []cloudharness.Message,
	stream *workerModelStream,
) (cloudharness.ModelCompleted, codesessions.HarnessModelFacts, error) {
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
	result, modelErr := model.Complete(ctx, history)
	facts, hasFacts := direct.facts()
	if !hasFacts {
		facts = codesessions.HarnessModelFacts{
			EndedAt:   time.Now().UTC().Truncate(time.Microsecond),
			ErrorType: "incomplete_response",
		}
	}
	if modelErr != nil {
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

func applyToolContinuationWork(task *cloudharness.ClaimedTask, inputs []cloudharness.StepInput) {
	if len(inputs) == 0 {
		return
	}
	if _, resumed := inputs[0].Message.Content.(cloudharness.ToolResult); !resumed {
		return
	}
	calls := make([]cloudharness.ToolCall, 0, len(inputs))
	for _, input := range inputs {
		if result, ok := input.Message.Content.(cloudharness.ToolResult); ok {
			calls = append(calls, cloudharness.ToolCall{ID: result.CallID})
		}
	}
	task.Work = cloudharness.ToolWork{Calls: calls}
}
