package fantasyadapter

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const offloadedImagePlaceholder = "[Earlier image omitted to preserve context budget]"

type FantasyModel struct {
	model            fantasy.LanguageModel
	tools            []fantasy.Tool
	systemPrompt     string
	runtimeReminder  string
	maxOutputTokens  *int64
	temperature      *float64
	topP             *float64
	topK             *int64
	presencePenalty  *float64
	frequencyPenalty *float64
	headers          map[string]string
	providerOptions  fantasy.ProviderOptions
	callbacks        StreamCallbacks
	allowMaxTokens   bool
}

type StreamCallbacks struct {
	OnTextDelta      fantasy.OnTextDeltaFunc
	OnReasoningStart fantasy.OnReasoningStartFunc
	OnReasoningEnd   fantasy.OnReasoningEndFunc
}

func NewModel(model fantasy.LanguageModel, tools []fantasy.Tool) *FantasyModel {
	return &FantasyModel{model: model, tools: tools}
}

func (m *FantasyModel) WithSystemPrompt(prompt string) *FantasyModel {
	model := *m
	model.systemPrompt = prompt
	return &model
}

func (m *FantasyModel) WithRuntimeReminder(reminder string) *FantasyModel {
	model := *m
	model.runtimeReminder = reminder
	return &model
}

func (m *FantasyModel) WithMaxOutputTokens(maxTokens *int64) *FantasyModel {
	model := *m
	model.maxOutputTokens = maxTokens
	return &model
}

func (m *FantasyModel) WithTemperature(temperature *float64) *FantasyModel {
	model := *m
	model.temperature = temperature
	return &model
}

func (m *FantasyModel) WithTopP(topP *float64) *FantasyModel {
	model := *m
	model.topP = topP
	return &model
}

func (m *FantasyModel) WithTopK(topK *int64) *FantasyModel {
	model := *m
	model.topK = topK
	return &model
}

func (m *FantasyModel) WithPresencePenalty(penalty *float64) *FantasyModel {
	model := *m
	model.presencePenalty = penalty
	return &model
}

func (m *FantasyModel) WithFrequencyPenalty(penalty *float64) *FantasyModel {
	model := *m
	model.frequencyPenalty = penalty
	return &model
}

func (m *FantasyModel) WithHeaders(headers map[string]string) *FantasyModel {
	model := *m
	model.headers = cloneHeaders(headers)
	return &model
}

func (m *FantasyModel) WithProviderOptions(options fantasy.ProviderOptions) *FantasyModel {
	model := *m
	model.providerOptions = options
	return &model
}

func (m *FantasyModel) WithStreamCallbacks(callbacks StreamCallbacks) *FantasyModel {
	model := *m
	model.callbacks = callbacks
	return &model
}

func (m *FantasyModel) WithAllowMaxTokens(allow bool) *FantasyModel {
	model := *m
	model.allowMaxTokens = allow
	return &model
}

func (m *FantasyModel) CompletePrompt(ctx context.Context, req harness.ModelRequest) (harness.ModelCompleted, error) {
	configured := m
	if req.Prompt.System != "" {
		configured = configured.WithSystemPrompt(req.Prompt.System)
	}
	if req.Prompt.RuntimeReminder != "" {
		configured = configured.WithRuntimeReminder(req.Prompt.RuntimeReminder)
	}
	return configured.Complete(ctx, req.History)
}

func (m *FantasyModel) Complete(ctx context.Context, history []harness.Message) (harness.ModelCompleted, error) {
	prompt := make(fantasy.Prompt, 0, len(history)+2)
	if m.systemPrompt != "" {
		prompt = append(prompt, fantasy.NewSystemMessage(m.systemPrompt))
	}
	for _, message := range history {
		converted, err := fantasyMessages(message)
		if err != nil {
			return harness.ModelCompleted{}, err
		}
		prompt = append(prompt, converted...)
	}
	if m.runtimeReminder != "" {
		prompt = append(prompt, fantasy.NewUserMessage(m.runtimeReminder))
	}
	if len(history) == 0 && m.runtimeReminder == "" {
		return harness.ModelCompleted{}, &fantasy.Error{Title: "invalid argument", Message: "prompt can't be empty when there are no messages"}
	}
	switch prompt[len(prompt)-1].Role {
	case fantasy.MessageRoleUser, fantasy.MessageRoleTool:
	default:
		return harness.ModelCompleted{}, &fantasy.Error{Title: "invalid argument", Message: "prompt can't be empty when the last message is not a user or tool message"}
	}
	var toolChoice *fantasy.ToolChoice
	if len(m.tools) > 0 {
		toolChoice = new(fantasy.ToolChoiceAuto)
	}
	stream, err := m.model.Stream(ctx, fantasy.Call{
		Prompt:           prompt,
		MaxOutputTokens:  m.maxOutputTokens,
		Temperature:      m.temperature,
		TopP:             m.topP,
		TopK:             m.topK,
		PresencePenalty:  m.presencePenalty,
		FrequencyPenalty: m.frequencyPenalty,
		Tools:            m.tools,
		ToolChoice:       toolChoice,
		Headers:          cloneHeaders(m.headers),
		ProviderOptions:  m.providerOptions,
	})
	if err != nil {
		return harness.ModelCompleted{}, err
	}
	return readModelStream(stream, m.callbacks, m.allowMaxTokens)
}

func fantasyMessages(message harness.Message) ([]fantasy.Message, error) {
	switch value := message.(type) {
	case harness.UserMessage:
		msg, err := fantasyUserMessage(value)
		if err != nil {
			return nil, err
		}
		return []fantasy.Message{msg}, nil
	case harness.AssistantMessage:
		parts := make([]fantasy.MessagePart, 0, len(value.Reasoning)+len(value.Calls)+1)
		for _, block := range value.Reasoning {
			parts = append(parts, fantasyReasoningPart(block))
		}
		if value.Text != "" {
			parts = append(parts, fantasy.TextPart{Text: value.Text})
		}
		for _, call := range value.Calls {
			if call.ID != "" {
				parts = append(parts, fantasy.ToolCallPart{
					ToolCallID: string(call.ID), ToolName: call.Name, Input: call.Arguments,
				})
			}
		}
		return []fantasy.Message{{Role: fantasy.MessageRoleAssistant, Content: parts}}, nil
	case harness.ToolResult:
		return fantasyToolResultMessages(value)
	default:
		return nil, fmt.Errorf("unsupported conversation message %T", message)
	}
}

func fantasyUserMessage(value harness.UserMessage) (fantasy.Message, error) {
	if len(value.Blocks) == 0 {
		return fantasy.Message{
			Role:    fantasy.MessageRoleUser,
			Content: []fantasy.MessagePart{fantasy.TextPart{Text: value.Text}},
		}, nil
	}
	parts := make([]fantasy.MessagePart, 0, len(value.Blocks))
	for _, block := range value.Blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, fantasy.TextPart{Text: block.Text})
			}
		case "image":
			if block.Offloaded {
				parts = append(parts, fantasy.TextPart{Text: offloadedImagePlaceholder})
				continue
			}
			if block.Data == "" || block.MediaType == "" {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil {
				return fantasy.Message{}, fmt.Errorf("decode user image block: %w", err)
			}
			if len(decoded) == 0 {
				continue
			}
			parts = append(parts, fantasy.FilePart{
				MediaType: block.MediaType,
				Data:      decoded,
			})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fantasy.TextPart{Text: value.Text})
	}
	return fantasy.Message{Role: fantasy.MessageRoleUser, Content: parts}, nil
}

func fantasyToolResultMessages(value harness.ToolResult) ([]fantasy.Message, error) {
	if value.Failed {
		return []fantasy.Message{{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{fantasy.ToolResultPart{
				ToolCallID: string(value.CallID),
				Output:     fantasy.ToolResultOutputContentError{Error: errors.New(value.Text)},
			}},
		}}, nil
	}
	validMedia := make([]harness.ToolMedia, 0, len(value.Media))
	offloadedCount := 0
	for _, item := range value.Media {
		if item.Offloaded {
			offloadedCount++
			continue
		}
		if item.Data != "" && item.MediaType != "" {
			validMedia = append(validMedia, item)
		}
	}
	text := value.Text
	for range offloadedCount {
		if text == "" {
			text = offloadedImagePlaceholder
		} else {
			text += "\n" + offloadedImagePlaceholder
		}
	}
	if len(validMedia) == 0 {
		return []fantasy.Message{{
			Role: fantasy.MessageRoleTool,
			Content: []fantasy.MessagePart{fantasy.ToolResultPart{
				ToolCallID: string(value.CallID),
				Output:     fantasy.ToolResultOutputContentText{Text: text},
			}},
		}}, nil
	}
	first := validMedia[0]
	result := []fantasy.Message{{
		Role: fantasy.MessageRoleTool,
		Content: []fantasy.MessagePart{fantasy.ToolResultPart{
			ToolCallID: string(value.CallID),
			Output: fantasy.ToolResultOutputContentMedia{
				Data:      first.Data,
				MediaType: first.MediaType,
				Text:      text,
			},
		}},
	}}
	if len(validMedia) > 1 {
		extraParts := make([]fantasy.MessagePart, 0, len(validMedia)-1)
		for _, item := range validMedia[1:] {
			decoded, err := base64.StdEncoding.DecodeString(item.Data)
			if err != nil || len(decoded) == 0 {
				continue
			}
			extraParts = append(extraParts, fantasy.FilePart{MediaType: item.MediaType, Data: decoded})
		}
		if len(extraParts) > 0 {
			result = append(result, fantasy.Message{Role: fantasy.MessageRoleUser, Content: extraParts})
		}
	}
	return result, nil
}

func fantasyUsage(value fantasy.Usage) *harness.Usage {
	if value == (fantasy.Usage{}) {
		return nil
	}
	return &harness.Usage{
		InputTokens:         value.InputTokens,
		OutputTokens:        value.OutputTokens,
		TotalTokens:         value.TotalTokens,
		CachedInputTokens:   value.CacheReadTokens,
		CacheCreationTokens: value.CacheCreationTokens,
	}
}
