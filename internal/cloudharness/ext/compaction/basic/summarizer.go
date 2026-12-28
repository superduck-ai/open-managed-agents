package basic

import (
	"context"
	"errors"
	"strings"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
)

const CompactionInstruction = "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.\n\n" +
	"Include:\n" +
	"- Current progress and key decisions made\n" +
	"- Important context, constraints, or user preferences\n" +
	"- What remains to be done (clear next steps)\n" +
	"- Any critical data, examples, or references needed to continue\n\n" +
	"Be concise, structured, and focused on helping the next LLM seamlessly continue the work.\n\n" +
	"- Output only the checkpoint text: do not call any tool.\n" +
	"- If the conversation contains an earlier " + compaction.SummaryOpenTag + " block, preserve facts that are still true and merge newer information into this summary instead of copying it forward.\n"

var (
	ErrSummaryToolCall    = errors.New("compaction returned unexpected tool calls")
	ErrTruncatedSummary   = errors.New("summarization truncated at the token limit")
	ErrEmptySummary       = errors.New("summarization produced no text summary content")
	ErrSummaryNotSmaller  = errors.New("summary is not smaller than the shadowed content")
	ErrNoSummaryModel     = errors.New("no provider/model available for summarization")
	ErrCompactionInactive = errors.New("compaction already in progress")
)

type SummarizationInput struct {
	ThreadID     harness.ThreadID
	SystemPrompt string
	Messages     []harness.Message
	Provider     string
	Model        string
	MaxTokens    int
}

type SummaryResult struct {
	RawOutput []harness.AssistantBlock
	Summary   string
	Provider  string
	Model     string
	MaxTokens int
	Usage     *harness.Usage
}

type Summarizer interface {
	Summarize(ctx context.Context, input SummarizationInput) (SummaryResult, error)
}

type SummarizerFunc func(ctx context.Context, input SummarizationInput) (SummaryResult, error)

func (f SummarizerFunc) Summarize(ctx context.Context, input SummarizationInput) (SummaryResult, error) {
	return f(ctx, input)
}

func SummaryText(completed harness.ModelCompleted) (string, error) {
	if completed.FinishReason == harness.FinishReasonMaxTokens {
		return "", ErrTruncatedSummary
	}
	if completed.FinishReason == harness.FinishReasonToolCalls || len(completed.Message.ToolCalls()) > 0 {
		return "", ErrSummaryToolCall
	}
	text := completed.Message.TextContent("\n")
	if err := ValidateSummaryText(text); err != nil {
		return "", err
	}
	return text, nil
}

func ValidateSummaryText(summary string) error {
	if strings.TrimSpace(summary) == "" {
		return ErrEmptySummary
	}
	return nil
}

func BuildSummarizationMessages(messages []harness.Message) []harness.Message {
	out := make([]harness.Message, 0, len(messages)+1)
	out = append(out, messages...)
	out = append(out, harness.UserMessage{
		Text:   CompactionInstruction,
		Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionInstruction},
	})
	return out
}

func NewModelSummarizer(model harness.Model) Summarizer {
	return SummarizerFunc(func(ctx context.Context, input SummarizationInput) (SummaryResult, error) {
		if model == nil {
			return SummaryResult{}, ErrNoSummaryModel
		}
		msgs := BuildSummarizationMessages(input.Messages)
		var completed harness.ModelCompleted
		var err error
		if promptModel, ok := model.(harness.PromptModel); ok {
			completed, err = promptModel.CompletePrompt(ctx, harness.ModelRequest{
				Prompt:  harness.AssembledPrompt{System: input.SystemPrompt},
				History: msgs,
			})
		} else {
			completed, err = model.Complete(ctx, msgs)
		}
		if err != nil {
			return SummaryResult{}, err
		}
		summaryText, err := SummaryText(completed)
		if err != nil {
			return SummaryResult{}, err
		}
		return SummaryResult{
			Summary:   summaryText,
			RawOutput: completed.Message.ContentBlocks(),
			Provider:  input.Provider,
			Model:     input.Model,
			MaxTokens: input.MaxTokens,
			Usage:     completed.Usage,
		}, nil
	})
}
