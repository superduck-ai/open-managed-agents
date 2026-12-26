package fantasy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
	PluginName = "llm-fantasy"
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

	httpClient, closeResponses := scopeResponses(req.HTTPClient)
	defer closeResponses()
	if req.DisableReasoning {
		switch req.APIBackend {
		case llm.APIBackendChatCompletions, llm.APIBackendResponses:
			req.Effort = "none"
		default:
			req.Effort = ""
			httpClient.Transport = &reasoningTransport{base: httpClient.Transport, disableThinking: true}
		}
	}
	if req.APIBackend == llm.APIBackendResponses && req.Effort != "" {
		httpClient.Transport = &reasoningTransport{base: httpClient.Transport, effort: req.Effort}
	}
	provider, err := buildFantasyProvider(req.APIBackend, req.BaseURL, req.APIKey, headers, httpClient)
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

	prefixBinding := req.APIBackend == "" || req.APIBackend == llm.APIBackendMessages
	if req.PrefixBinding != nil {
		prefixBinding = *req.PrefixBinding
	}
	idleTimeout := c.resolveIdleTimeout(req.StreamIdleTimeout)

	promptCaching := req.APIBackend == "" || req.APIBackend == llm.APIBackendMessages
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
		WithDisableToolCalls(req.DisableToolCalls).
		WithRoute(req.Provider, req.ModelID).
		WithPrefixBinding(prefixBinding).
		WithPromptCaching(promptCaching).
		WithStreamIdleTimeout(idleTimeout)
	adapter.firstTokenTimeout = req.FirstTokenTimeout
	adapter.requestTimeout = req.RequestTimeout

	if options := requestProviderOptions(req); options != nil {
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
	switch apiBackend {
	case llm.APIBackendChatCompletions:
		chatBase, err := openAIBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		return openaicompat.New(
			openaicompat.WithBaseURL(chatBase),
			openaicompat.WithAPIKey(apiKey),
			openaicompat.WithHTTPClient(client),
			openaicompat.WithHeaders(headers),
		)
	case llm.APIBackendResponses:
		responsesBase, err := openAIBaseURL(baseURL)
		if err != nil {
			return nil, err
		}
		return openai.New(
			openai.WithBaseURL(responsesBase),
			openai.WithAPIKey(apiKey),
			openai.WithHTTPClient(client),
			openai.WithHeaders(headers),
			openai.WithUseResponsesAPI(),
			openai.WithResponsesAPIFunc(func(string) bool { return true }),
		)
	default:
		return anthropic.New(
			anthropic.WithBaseURL(baseURL),
			anthropic.WithAPIKey(apiKey),
			anthropic.WithHTTPClient(client),
			anthropic.WithHeaders(headers),
		)
	}
}

func openAIBaseURL(rawURL string) (string, error) {
	trimmed := strings.TrimRight(rawURL, "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed, nil
	}
	return url.JoinPath(trimmed, "v1")
}

func requestProviderOptions(req llm.CallRequest) fantasysdk.ProviderOptions {
	switch req.APIBackend {
	case llm.APIBackendChatCompletions:
		opts := &openaicompat.ProviderOptions{}
		if req.Effort != "" {
			e := openai.ReasoningEffort(req.Effort)
			opts.ReasoningEffort = &e
		}
		if cacheKey := derivePromptCacheKey(req); cacheKey != "" {
			opts.ExtraBody = map[string]any{
				"prompt_cache_key": cacheKey,
			}
		}
		if opts.ReasoningEffort == nil && len(opts.ExtraBody) == 0 {
			return nil
		}
		return openaicompat.NewProviderOptions(opts)
	case llm.APIBackendResponses:
		opts := &openai.ResponsesProviderOptions{}
		if req.Effort != "" {
			e := openai.ReasoningEffort(req.Effort)
			summary := "auto"
			opts.ReasoningEffort = &e
			opts.ReasoningSummary = &summary
			opts.Include = []openai.IncludeType{openai.IncludeReasoningEncryptedContent}
		}
		if cacheKey := derivePromptCacheKey(req); cacheKey != "" {
			opts.PromptCacheKey = &cacheKey
		}
		if opts.ReasoningEffort == nil && opts.PromptCacheKey == nil {
			return nil
		}
		return openai.NewResponsesProviderOptions(opts)
	default:
		if req.Effort == "" {
			return nil
		}
		e := anthropic.Effort(req.Effort)
		return anthropic.NewProviderOptions(&anthropic.ProviderOptions{
			Effort: &e,
		})
	}
}

func derivePromptCacheKey(req llm.CallRequest) string {
	if req.Prompt.System == "" && len(req.Tools) == 0 && req.ThreadID == "" {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(req.Provider))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(req.ModelID))
	_, _ = h.Write([]byte{0})
	if req.ThreadID != "" {
		_, _ = h.Write([]byte("thread:"))
		_, _ = h.Write([]byte(req.ThreadID))
		_, _ = h.Write([]byte{0})
	} else if first := firstHistoryCacheScope(req.History); first != "" {
		_, _ = h.Write([]byte("first:"))
		_, _ = h.Write([]byte(first))
		_, _ = h.Write([]byte{0})
	}
	_, _ = h.Write([]byte(req.Prompt.System))
	for _, tool := range req.Tools {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(tool.Name))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(tool.Description))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(tool.InputSchema)
	}
	return "oma:" + hex.EncodeToString(h.Sum(nil))[:32]
}

func firstHistoryCacheScope(history []harness.Message) string {
	for _, msg := range history {
		switch typed := msg.(type) {
		case harness.UserMessage:
			if typed.Text != "" {
				return "user:" + typed.Text
			}
			for _, block := range typed.Blocks {
				if block.Text != "" {
					return "user:" + block.Text
				}
			}
		case harness.AssistantMessage:
			if text := typed.TextContent("\n"); text != "" {
				return "assistant:" + text
			}
		}
	}
	return ""
}

type reasoningTransport struct {
	base            http.RoundTripper
	effort          string
	disableThinking bool
}

func (t *reasoningTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		return t.base.RoundTrip(req)
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	var patched []byte
	if !t.disableThinking {
		patched = injectResponsesReasoningEffort(raw, t.effort)
	} else {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		if body == nil {
			return nil, errors.New("missing messages payload")
		}
		body["thinking"] = json.RawMessage(`{"type":"disabled"}`)
		patched, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(patched))
	cloned.ContentLength = int64(len(patched))
	cloned.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(patched)), nil }
	return t.base.RoundTrip(cloned)
}

func injectResponsesReasoningEffort(raw []byte, effort string) []byte {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return raw
	}
	if existing, ok := body["reasoning"]; ok && existing != nil {
		reasoning, ok := existing.(map[string]any)
		if !ok {
			return raw
		}
		if _, hasEffort := reasoning["effort"]; hasEffort {
			return raw
		}
		reasoning["effort"] = effort
	} else {
		body["reasoning"] = map[string]any{"effort": effort}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return encoded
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
