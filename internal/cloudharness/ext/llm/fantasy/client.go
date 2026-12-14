package fantasy

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	fantasysdk "charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

const (
	PluginName                       = "llm-fantasy"
	anthropicInterleavedThinkingBeta = "interleaved-thinking-2025-05-14"
)

type ClientOptions struct {
	StreamIdleTimeout time.Duration
	UserAgent         string
}

type Client struct {
	defaultIdleTimeout time.Duration
	defaultUserAgent   string
}

func NewClient(opts ...ClientOptions) *Client {
	var cfg ClientOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	return &Client{
		defaultIdleTimeout: cfg.StreamIdleTimeout,
		defaultUserAgent:   cfg.UserAgent,
	}
}

func (c *Client) Name() string {
	return PluginName
}

func (c *Client) Complete(ctx context.Context, req llm.CallRequest) (harness.ModelCompleted, error) {
	headers := cloneRequestHeaders(req.Headers)
	if req.Purpose != "" {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["X-OMA-Model-Purpose"] = req.Purpose
	}
	if req.Purpose == "" && req.APIBackend != llm.APIBackendChatCompletions && req.Effort != "" && !hasHeaderFold(headers, "anthropic-beta") {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["anthropic-beta"] = anthropicInterleavedThinkingBeta
	}

	provider, err := buildFantasyProvider(req.APIBackend, req.BaseURL, req.APIKey, headers, req.HTTPClient)
	if err != nil {
		return harness.ModelCompleted{}, llm.NewError(llm.CodeInvalidConfig, "configure fantasy model provider", err)
	}
	langModel, err := provider.LanguageModel(ctx, req.ModelID)
	if err != nil {
		return harness.ModelCompleted{}, llm.NewError(llm.CodeInvalidConfig, "configure fantasy language model", err)
	}
	tools, err := ProjectTools(req.Tools)
	if err != nil {
		return harness.ModelCompleted{}, llm.NewError(llm.CodeInvalidConfig, "project fantasy tools", err)
	}

	prefixBinding := req.APIBackend != llm.APIBackendChatCompletions
	if req.PrefixBinding != nil {
		prefixBinding = *req.PrefixBinding
	}
	idleTimeout := c.resolveIdleTimeout(req.StreamIdleTimeout)

	adapter := NewModel(langModel, tools).
		WithSystemPrompt(req.Prompt.System).
		WithRuntimeReminder(req.Prompt.RuntimeReminder).
		WithMaxOutputTokens(req.MaxOutputTokens).
		WithTemperature(req.Temperature).
		WithTopP(req.TopP).
		WithTopK(req.TopK).
		WithPresencePenalty(req.PresencePenalty).
		WithFrequencyPenalty(req.FrequencyPenalty).
		WithUserAgent(cmp.Or(req.UserAgent, c.defaultUserAgent)).
		WithAllowMaxTokens(req.AllowMaxTokens).
		WithRoute(req.Provider, req.ModelID).
		WithPrefixBinding(prefixBinding).
		WithStreamIdleTimeout(idleTimeout)

	if options := effortProviderOptions(req.APIBackend, req.Effort); options != nil {
		adapter = adapter.WithProviderOptions(options)
	}
	adapter = adapter.WithStreamCallbacks(bridgeStreamCallbacks(req.Callbacks))
	return adapter.Complete(ctx, req.History)
}

func (c *Client) resolveIdleTimeout(requested time.Duration) time.Duration {
	if requested < 0 {
		return 0
	}
	if requested > 0 {
		return requested
	}
	if c != nil && c.defaultIdleTimeout > 0 {
		return c.defaultIdleTimeout
	}
	return llm.DefaultStreamIdleTimeout
}

func buildFantasyProvider(apiBackend, baseURL, apiKey string, headers map[string]string, client *http.Client) (fantasysdk.Provider, error) {
	if apiBackend == llm.APIBackendChatCompletions {
		chatBase, err := chatCompletionsBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		return openaicompat.New(
			openaicompat.WithBaseURL(chatBase),
			openaicompat.WithAPIKey(apiKey),
			openaicompat.WithHTTPClient(client),
			openaicompat.WithHeaders(headers),
		)
	}
	return anthropic.New(
		anthropic.WithBaseURL(baseURL),
		anthropic.WithAPIKey(apiKey),
		anthropic.WithHTTPClient(client),
		anthropic.WithHeaders(headers),
	)
}

func chatCompletionsBaseURL(rawURL string) (string, error) {
	trimmed := strings.TrimRight(rawURL, "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed, nil
	}
	return url.JoinPath(trimmed, "v1")
}

func effortProviderOptions(apiBackend, effort string) fantasysdk.ProviderOptions {
	if effort == "" {
		return nil
	}
	if apiBackend == llm.APIBackendChatCompletions {
		e := openai.ReasoningEffort(effort)
		return openaicompat.NewProviderOptions(&openaicompat.ProviderOptions{
			ReasoningEffort: &e,
		})
	}
	e := anthropic.Effort(effort)
	return anthropic.NewProviderOptions(&anthropic.ProviderOptions{
		Effort: &e,
	})
}

func bridgeStreamCallbacks(callbacks llm.StreamCallbacks) StreamCallbacks {
	var bridged StreamCallbacks
	if callbacks.OnTextDelta != nil {
		bridged.OnTextDelta = callbacks.OnTextDelta
	}
	if callbacks.OnReasoningStart != nil {
		bridged.OnReasoningStart = func(id string, content fantasysdk.ReasoningContent) error {
			return callbacks.OnReasoningStart(id, content.Text)
		}
	}
	if callbacks.OnReasoningDelta != nil {
		bridged.OnReasoningDelta = callbacks.OnReasoningDelta
	}
	if callbacks.OnReasoningEnd != nil {
		bridged.OnReasoningEnd = func(id string, content fantasysdk.ReasoningContent) error {
			return callbacks.OnReasoningEnd(id, content.Text)
		}
	}
	return bridged
}

func cloneRequestHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	return maps.Clone(headers)
}

func hasHeaderFold(headers map[string]string, target string) bool {
	for k := range headers {
		if strings.EqualFold(k, target) {
			return true
		}
	}
	return false
}
