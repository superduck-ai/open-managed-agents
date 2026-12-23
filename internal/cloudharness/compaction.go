package cloudharness

import "fmt"

const (
	LargeContextWindowThreshold = 200_000
	LargeContextWindowBuffer    = 20_000
	SmallContextWindowRatio     = 0.2
)

func UsageIsZero(usage Usage) bool {
	return usage.InputTokens == 0 &&
		usage.OutputTokens == 0 &&
		usage.TotalTokens == 0 &&
		usage.CachedInputTokens == 0 &&
		usage.CacheCreationTokens == 0
}

func ContextTokens(usage Usage) int64 {
	return usage.InputTokens + usage.CachedInputTokens + usage.CacheCreationTokens
}

func StepContextTokens(usage *Usage, estimatedInput, estimatedOutput int64) int64 {
	if usage != nil && !UsageIsZero(*usage) {
		return ContextTokens(*usage) + usage.OutputTokens
	}
	return estimatedInput + estimatedOutput
}

func ShouldAutoCompact(contextWindow, usedTokens int64) bool {
	if contextWindow <= 0 || usedTokens <= 0 {
		return false
	}
	var threshold int64
	if contextWindow > LargeContextWindowThreshold {
		threshold = LargeContextWindowBuffer
	} else {
		threshold = int64(float64(contextWindow) * SmallContextWindowRatio)
	}
	return contextWindow-usedTokens <= threshold
}

func CompactionContinuation(taskID, originalPrompt string) (string, UserMessage) {
	return taskID + ":continue", UserMessage{
		Text:   CompactionContinuationPrompt(originalPrompt),
		Source: &UserMessageSource{Kind: MessageSourceCompactionContinuation},
	}
}

func CompactionContinuationPrompt(originalPrompt string) string {
	return fmt.Sprintf("The previous session was interrupted because it got too long, the initial user request was: `%s`", originalPrompt)
}

func EstimatePromptTokens(systemPrompt string, history []Message, reminder string) int64 {
	tokens := approxTokenCount(systemPrompt) + approxTokenCount(reminder)
	for _, message := range history {
		tokens += EstimateMessageTokens(message)
	}
	return tokens
}

func EstimateAssistantTokens(message AssistantMessage) int64 {
	return EstimateMessageTokens(message)
}

func EstimateMessageTokens(message Message) int64 {
	switch value := message.(type) {
	case UserMessage:
		tokens := approxTokenCount("user")
		if len(value.Blocks) > 0 {
			for _, block := range value.Blocks {
				if block.Type == "text" {
					tokens += approxTokenCount(block.Text)
				}
			}
			return tokens
		}
		return tokens + approxTokenCount(value.Text)
	case AssistantMessage:
		tokens := approxTokenCount("assistant")
		for _, block := range value.ContentBlocks() {
			switch block.Type {
			case AssistantBlockTypeText:
				tokens += approxTokenCount(block.Text)
			case AssistantBlockTypeReasoning:
				if block.Reasoning != nil {
					tokens += approxTokenCount(block.Reasoning.Text)
				}
			case AssistantBlockTypeToolCall:
				if block.Call != nil {
					tokens += approxTokenCount(block.Call.Name) + approxTokenCount(block.Call.Arguments)
				}
			}
		}
		return tokens
	case ToolResult:
		return approxTokenCount("tool") + approxTokenCount(string(value.CallID)) + approxTokenCount(value.Text)
	default:
		return 0
	}
}

func approxTokenCount(text string) int64 {
	if text == "" {
		return 0
	}
	return int64((len(text) + 3) / 4)
}
