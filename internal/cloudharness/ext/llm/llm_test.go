package llm_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

type stubCodedError struct {
	code string
	msg  string
}

func (e stubCodedError) Error() string     { return e.msg }
func (e stubCodedError) ErrorCode() string { return e.code }

func TestErrorConstructionAndExtraction(t *testing.T) {
	cause := errors.New("socket reset")
	err := llm.NewError(llm.CodeTransport, "", cause)
	if err.Error() != "socket reset" || err.ErrorCode() != string(llm.CodeTransport) || !errors.Is(err, cause) {
		t.Fatalf("NewError = %+v", err)
	}
	if code := llm.CodeOf(fmt.Errorf("wrapped: %w", err)); code != llm.CodeTransport {
		t.Fatalf("CodeOf = %q, want %q", code, llm.CodeTransport)
	}
	if code := llm.CodeOf(stubCodedError{code: "CUSTOM_ERR", msg: "boom"}); code != "CUSTOM_ERR" {
		t.Fatalf("CodeOf(coded) = %q, want CUSTOM_ERR", code)
	}
	failure := llm.Failure{
		Code:       llm.CodeRateLimit,
		Message:    "slow down",
		Status:     http.StatusTooManyRequests,
		RetryAfter: 2 * time.Second,
		RequestID:  "req_123",
	}
	fromFailure := llm.FromFailure(failure, nil)
	got, ok := llm.FailureOf(fmt.Errorf("outer: %w", fromFailure))
	if !ok || got != failure {
		t.Fatalf("FailureOf = (%+v, %t), want %+v", got, ok, failure)
	}
	if llm.HTTPStatusCode(418) != "HTTP_418" || llm.HTTPStatusCode(99) != llm.CodeUnknown {
		t.Fatalf("HTTPStatusCode mismatch")
	}
}

func TestContextOverflowAndQuotaClassifiers(t *testing.T) {
	overflowSamples := []string{
		"prompt is too long: 210000 tokens > 200000 maximum",
		"This model's maximum context length is 128000 tokens.",
		"context_length_exceeded",
		"input is too large for the model's context window",
		"InternalError.Algo.InvalidParameter: Range of input length should be [1, 32768]",
	}
	for _, sample := range overflowSamples {
		if !llm.IsContextWindowExceededText(sample) {
			t.Fatalf("IsContextWindowExceededText(%q) = false, want true", sample)
		}
		if !llm.IsContextWindowExceededError(errors.New(sample), "") {
			t.Fatalf("IsContextWindowExceededError(%q) = false, want true", sample)
		}
	}
	if llm.IsContextWindowExceededText("upstream 500 internal error") {
		t.Fatal("matched generic 500 error as context overflow")
	}
	if !llm.IsContextWindowExceededError(nil, string(llm.CodeContextWindowExceeded)) {
		t.Fatal("expected explicit CodeContextWindowExceeded errorType to match")
	}

	quotaSamples := []string{
		"insufficient_quota: billing balance empty",
		"You exceeded your current quota, please check your plan",
		"usage_limit_reached",
		"credits exhausted",
		"out of budget",
	}
	for _, sample := range quotaSamples {
		if !llm.IsQuotaExceededText(sample) {
			t.Fatalf("IsQuotaExceededText(%q) = false, want true", sample)
		}
	}
	if llm.IsQuotaExceededText("rate limit exceeded, retry in 2s") {
		t.Fatal("matched rate limit as quota exceeded")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if d, ok := llm.ParseRetryAfter(map[string]string{
		"Retry-After-Ms": "1500",
		"Retry-After":    "10",
	}, now); !ok || d != 1500*time.Millisecond {
		t.Fatalf("retry-after-ms = (%s, %t), want 1.5s", d, ok)
	}
	if d, ok := llm.ParseRetryAfter(map[string]string{"retry-after": " 3.5 "}, now); !ok || d != 3500*time.Millisecond {
		t.Fatalf("retry-after seconds = (%s, %t), want 3.5s", d, ok)
	}
	target := now.Add(7 * time.Second).Format(http.TimeFormat)
	if d, ok := llm.ParseRetryAfter(map[string]string{"Retry-After": target}, now); !ok || d != 7*time.Second {
		t.Fatalf("retry-after http-date = (%s, %t), want 7s", d, ok)
	}
	if _, ok := llm.ParseRetryAfter(map[string]string{"Retry-After": "0"}, now); ok {
		t.Fatal("expected zero retry-after to be ignored")
	}
	if _, ok := llm.ParseRetryAfter(map[string]string{"Retry-After": "invalid"}, now); ok {
		t.Fatal("expected invalid retry-after to be ignored")
	}
}

func TestRetryPolicyResolutionAndDelay(t *testing.T) {
	def, err := llm.ResolveRetryPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	if def.Mode != llm.RetryModeNormal || def.MaxRetries != llm.DefaultMaxRetries || !def.AllowsCode(llm.CodeRateLimit) || def.AllowsCode(llm.CodeAuth) {
		t.Fatalf("unexpected default policy: %+v", def)
	}

	zero := 0.0
	maxRetries := 2
	alwaysPolicy, err := llm.ResolveRetryPolicy(&llm.RetryPolicyConfig{
		Mode:           llm.RetryModeAlways,
		MaxRetries:     &maxRetries,
		RetryableCodes: []llm.Code{llm.CodeAuth},
		Backoff: llm.BackoffConfig{
			InitialDelay: 100 * time.Millisecond,
			MaxDelay:     400 * time.Millisecond,
			JitterRatio:  &zero,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if alwaysPolicy.MaxRetries != 0 || len(alwaysPolicy.RetryableCodes) != 0 || !alwaysPolicy.AllowsCode(llm.CodeAuth) {
		t.Fatalf("always policy should ignore normal-only fields: %+v", alwaysPolicy)
	}
	if d := alwaysPolicy.ComputeDelay(1, 0, nil); d != 100*time.Millisecond {
		t.Fatalf("retry 1 delay = %s, want 100ms", d)
	}
	if d := alwaysPolicy.ComputeDelay(2, 0, nil); d != 200*time.Millisecond {
		t.Fatalf("retry 2 delay = %s, want 200ms", d)
	}
	if d := alwaysPolicy.ComputeDelay(5, 0, nil); d != 400*time.Millisecond {
		t.Fatalf("retry 5 delay = %s, want capped 400ms", d)
	}
	if d := alwaysPolicy.ComputeDelay(1, 250*time.Millisecond, nil); d != 250*time.Millisecond {
		t.Fatalf("provider retry-after within max = %s, want 250ms", d)
	}
	if d := alwaysPolicy.ComputeDelay(1, 5*time.Second, nil); d != 100*time.Millisecond {
		t.Fatalf("provider retry-after above max = %s, want fallback 100ms", d)
	}
	if d, ok := alwaysPolicy.ResolveDelay(1, 5*time.Second, nil); !ok || d != 100*time.Millisecond {
		t.Fatalf("always ResolveDelay above max = (%s, %t), want (100ms, true)", d, ok)
	}
	if d, ok := alwaysPolicy.ResolveDelay(1, 250*time.Millisecond, nil); !ok || d != 250*time.Millisecond {
		t.Fatalf("always ResolveDelay within max = (%s, %t), want (250ms, true)", d, ok)
	}

	normalPolicy, err := llm.ResolveRetryPolicy(&llm.RetryPolicyConfig{
		Mode: llm.RetryModeNormal,
		Backoff: llm.BackoffConfig{
			InitialDelay: 100 * time.Millisecond,
			MaxDelay:     400 * time.Millisecond,
			JitterRatio:  &zero,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := normalPolicy.ResolveDelay(1, 5*time.Second, nil); ok || d != 0 {
		t.Fatalf("normal ResolveDelay above max = (%s, %t), want (0, false)", d, ok)
	}
	if d, ok := normalPolicy.ResolveDelay(1, 300*time.Millisecond, nil); !ok || d != 300*time.Millisecond {
		t.Fatalf("normal ResolveDelay within max = (%s, %t), want (300ms, true)", d, ok)
	}

	jitter := 0.2
	jitterPolicy, err := llm.ResolveRetryPolicy(&llm.RetryPolicyConfig{
		Backoff: llm.BackoffConfig{
			InitialDelay: 100 * time.Millisecond,
			MaxDelay:     500 * time.Millisecond,
			JitterRatio:  &jitter,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if d := jitterPolicy.ComputeDelay(1, 0, func() float64 { return 0 }); d != 80*time.Millisecond {
		t.Fatalf("min jitter delay = %s, want 80ms", d)
	}
	if d := jitterPolicy.ComputeDelay(1, 0, func() float64 { return 1 }); d != 120*time.Millisecond {
		t.Fatalf("max jitter delay = %s, want 120ms", d)
	}

	p1, err := llm.ResolveRetryPolicy(&llm.RetryPolicyConfig{
		RetryableCodes: []llm.Code{llm.CodeServer, llm.CodeRateLimit},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := llm.ResolveRetryPolicy(&llm.RetryPolicyConfig{
		RetryableCodes: []llm.Code{llm.CodeRateLimit, llm.CodeServer},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Key() != p2.Key() {
		t.Fatalf("expected order-independent retryable code key: %q vs %q", p1.Key(), p2.Key())
	}

	invalidConfigs := []*llm.RetryPolicyConfig{
		{Mode: "bogus"},
		{MaxRetries: new(-1)},
		{RetryableCodes: []llm.Code{}},
		{RetryableCodes: []llm.Code{llm.CodeRateLimit, llm.CodeRateLimit}},
		{Backoff: llm.BackoffConfig{InitialDelay: 2 * time.Second, MaxDelay: time.Second}},
	}
	for i, bad := range invalidConfigs {
		if _, err := llm.ResolveRetryPolicy(bad); err == nil {
			t.Fatalf("invalid config %d unexpectedly succeeded", i)
		}
	}
}

func TestComputePrefixDigestStabilityAndSensitivity(t *testing.T) {
	tools := []harness.ToolSchema{{
		Name:        "Bash",
		Description: "Run shell",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}}
	prefix := []harness.Message{
		harness.UserMessage{Text: "hello"}, harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ReasoningAssistantBlock(harness.ReasoningBlock{Text: "plan",
				Signature: "sig_1",
				Provider:  "anthropic",
				Model:     "claude", PrefixDigest: "old"}), harness.
			TextAssistantBlock("thinking"), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash",
			Arguments: "{}"})}),

		harness.ToolResult{CallID: "c1", Text: "ok"},
	}
	d1 := llm.ComputePrefixDigest("sys", tools, prefix)
	if d1 == "" {
		t.Fatal("expected non-empty prefix digest")
	}

	reorderedPrefix := slices.Clone(prefix)
	reorderedPrefix[1] = harness.NewAssistantMessage([]harness.
		AssistantBlock{harness.
		ReasoningAssistantBlock(harness.ReasoningBlock{Text: "plan",
			Signature: "sig_changed",
			Provider:  "other",
			Model:     "m2", PrefixDigest: "new"}), harness.
		TextAssistantBlock("thinking"), harness.ToolCallAssistantBlock(harness.ToolCall{ID: "c1", Name: "Bash",
		Arguments: "{}"})})

	if d2 := llm.ComputePrefixDigest("sys", tools, reorderedPrefix); d2 != d1 {
		t.Fatalf("expected signature/provenance metadata not to alter prefix digest: %s vs %s", d1, d2)
	}

	if dSys := llm.ComputePrefixDigest("sys-v2", tools, prefix); dSys == d1 {
		t.Fatal("expected system prompt change to alter digest")
	}
	if dTools := llm.ComputePrefixDigest("sys", nil, prefix); dTools == d1 {
		t.Fatal("expected tools change to alter digest")
	}
	changedHistory := slices.Clone(prefix)
	changedHistory[2] = harness.ToolResult{CallID: "c1", Text: "changed"}
	if dHist := llm.ComputePrefixDigest("sys", tools, changedHistory); dHist == d1 {
		t.Fatal("expected history change to alter digest")
	}

	withHeader := append([]harness.Message{
		harness.RequestHeader{
			Reason: harness.RequestHeaderReasonInitial,
			Digest: "abc",
			Config: harness.RequestModelConfig{Model: "m1"},
			System: "sys",
			Tools:  tools,
		},
		harness.UnknownMessage{
			Kind: "future_annotation",
			Raw:  json.RawMessage(`{"kind":"future_annotation","ignorable":true}`),
		},
	}, prefix...)
	if dWithHeader := llm.ComputePrefixDigest("sys", tools, withHeader); dWithHeader != d1 {
		t.Fatalf("expected RequestHeader and UnknownMessage not to alter prefix digest: %s vs %s", d1, dWithHeader)
	}
}
