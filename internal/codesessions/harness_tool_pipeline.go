package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/guard"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type harnessDispatchPolicyKey struct{}

type harnessDispatchPolicy struct {
	permission resolvedToolPermission
	decision   string
	enabled    bool
}

type harnessSandboxRawKey struct{}

type harnessMCPRawKey struct{}

type harnessMCPRawPayload struct {
	state   string
	rawJSON json.RawMessage
	errMsg  string
}

type harnessToolPipelines struct {
	dispatch *harness.ToolPipeline
	sandbox  *harness.ToolPipeline
	mcp      *harness.ToolPipeline
}

var (
	defaultHarnessToolPipelinesOnce sync.Once
	defaultHarnessToolPipelines     harnessToolPipelines
)

func harnessToolPipelinesInstance() harnessToolPipelines {
	defaultHarnessToolPipelinesOnce.Do(func() {
		defaultHarnessToolPipelines = buildHarnessToolPipelines()
	})
	return defaultHarnessToolPipelines
}

func buildHarnessToolPipelines() harnessToolPipelines {
	dispatchStep, _ := harness.NewExtensionBuilder().
		Use(guard.NewToolApprovalExtension("oma-tool-permission", 100, func(ctx context.Context, _ harness.ToolExecution) (harness.PreToolDecision, error) {
			policy, ok := ctx.Value(harnessDispatchPolicyKey{}).(harnessDispatchPolicy)
			if !ok {
				return harness.PreToolDecision{Kind: harness.PreToolAllow}, nil
			}
			switch policy.permission {
			case resolvedToolPermissionDeny:
				return harness.PreToolDecision{Kind: harness.PreToolDeny, Code: "POLICY_DENY", Reason: "Tool call denied by session policy."}, nil
			case resolvedToolPermissionAsk:
				return harness.PreToolDecision{Kind: harness.PreToolAsk, Reason: "Tool call requires confirmation."}, nil
			default:
				return harness.PreToolDecision{Kind: harness.PreToolAllow}, nil
			}
		})).
		UseToolGuard("oma-execution-policy", func(ctx context.Context, _ harness.ToolExecution) *harness.ToolGuardDenial {
			policy, ok := ctx.Value(harnessDispatchPolicyKey{}).(harnessDispatchPolicy)
			if !ok {
				return nil
			}
			if !policy.enabled || !harnessPermissionAllowsExecution(policy.permission, policy.decision) {
				return &harness.ToolGuardDenial{Code: "POLICY_DENY", Reason: "Tool call is no longer allowed by the session policy."}
			}
			return nil
		}).
		Build()

	outputLimitExt := toolpolicy.NewToolOutputLimitExtension("oma-tool-output-limit", 200, toolpolicy.ToolOutputLimitConfig{
		MaxBytes: sessioncontract.HarnessToolResultMaxBytes,
		Suffix:   "\n[Tool result truncated]",
	})

	sandboxStep, _ := harness.NewExtensionBuilder().
		UseToolPost("oma-sandbox-normalize", 100, func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
			call, ok := ctx.Value(harnessSandboxRawKey{}).(db.SandboxToolCall)
			if !ok {
				return next(ctx, exec, result)
			}
			normalized := normalizeSandboxToolResult(call)
			normalized.CallID = exec.Call.ID
			return next(ctx, exec, normalized)
		}).
		Use(outputLimitExt).
		Build()

	mcpStep, _ := harness.NewExtensionBuilder().
		UseToolPost("oma-mcp-normalize", 100, func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
			raw, ok := ctx.Value(harnessMCPRawKey{}).(harnessMCPRawPayload)
			if !ok {
				return next(ctx, exec, result)
			}
			normalized, shouldTruncate := normalizeMCPToolResult(raw.state, raw.rawJSON, raw.errMsg)
			normalized.CallID = exec.Call.ID
			if !shouldTruncate {
				return harness.PostToolDecision{Kind: harness.PostToolAccept, Result: normalized}, nil
			}
			return next(ctx, exec, normalized)
		}).
		Use(outputLimitExt).
		Build()

	return harnessToolPipelines{
		dispatch: dispatchStep.ToolPipeline(),
		sandbox:  sandboxStep.ToolPipeline(),
		mcp:      mcpStep.ToolPipeline(),
	}
}

func evaluateHarnessToolBeforeDispatch(ctx context.Context, toolName string, pool harness.ToolPool, permission resolvedToolPermission) harness.PreToolDecision {
	policyCtx := context.WithValue(ctx, harnessDispatchPolicyKey{}, harnessDispatchPolicy{
		permission: permission,
		enabled:    true,
	})
	decision, err := harnessToolPipelinesInstance().dispatch.BeforeDispatch(policyCtx, harness.ToolExecution{
		Call: harness.ToolCall{Name: toolName},
		Pool: pool,
	})
	if err != nil {
		return harness.PreToolDecision{Kind: harness.PreToolDeny, Reason: err.Error()}
	}
	return decision
}

func checkHarnessToolExecutionGuard(ctx context.Context, toolName string, pool harness.ToolPool, permission resolvedToolPermission, decision string, enabled bool) bool {
	policyCtx := context.WithValue(ctx, harnessDispatchPolicyKey{}, harnessDispatchPolicy{
		permission: permission,
		decision:   decision,
		enabled:    enabled,
	})
	denial := harnessToolPipelinesInstance().dispatch.CheckGuards(policyCtx, harness.ToolExecution{
		Call: harness.ToolCall{Name: toolName},
		Pool: pool,
	})
	return denial == nil
}

func runSandboxResultPipeline(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	ctx := context.WithValue(context.Background(), harnessSandboxRawKey{}, call)
	outcome := harnessToolPipelinesInstance().sandbox.AfterResult(ctx, harness.ToolExecution{
		Call: harness.ToolCall{ID: harness.ToolCallID(call.UUID), Name: call.ToolName},
		Pool: harness.ToolPoolSandbox,
	}, harness.ToolResult{})
	return toSessionContractToolResult(outcome.Result)
}

func truncateHarnessMCPOutput(value string) string {
	return toolpolicy.TruncateToolOutput(value, sessioncontract.HarnessToolResultMaxBytes, 0, "\n[Tool result truncated]")
}

func runMCPResultPipeline(state string, rawJSON json.RawMessage, errMsg string) sessioncontract.HarnessToolResult {
	ctx := context.WithValue(context.Background(), harnessMCPRawKey{}, harnessMCPRawPayload{
		state:   state,
		rawJSON: rawJSON,
		errMsg:  errMsg,
	})
	outcome := harnessToolPipelinesInstance().mcp.AfterResult(ctx, harness.ToolExecution{
		Pool: harness.ToolPoolMCP,
	}, harness.ToolResult{})
	return toSessionContractToolResult(outcome.Result)
}

func toSessionContractToolResult(result harness.ToolResult) sessioncontract.HarnessToolResult {
	var media []sessioncontract.HarnessToolMedia
	if len(result.Media) > 0 {
		media = make([]sessioncontract.HarnessToolMedia, len(result.Media))
		for i, item := range result.Media {
			media[i] = sessioncontract.HarnessToolMedia{
				MediaType:        item.MediaType,
				Data:             item.Data,
				AttachmentSHA256: item.AttachmentSHA256,
				SizeBytes:        item.SizeBytes,
				Width:            item.Width,
				Height:           item.Height,
			}
		}
	}
	return sessioncontract.HarnessToolResult{
		Text:   result.Text,
		Media:  media,
		Failed: result.Failed,
	}
}

func normalizeSandboxToolResult(call db.SandboxToolCall) harness.ToolResult {
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
		IsError           bool                     `json:"isError"`
	}
	if len(call.Result) > 0 && json.Unmarshal(call.Result, &output) != nil {
		return harness.ToolResult{
			Text:   "The sandbox result could not be read. Verify external state before repeating operations with side effects.",
			Failed: true,
		}
	}
	failed := call.State != "succeeded" || output.IsError
	if call.ToolName == "bash" && !failed {
		textBlocks := make([]ModelRequestContent, len(output.Content))
		for i, block := range output.Content {
			textBlocks[i] = ModelRequestContent{Type: block.Type, Text: block.Text}
		}
		if stdout, ok := successfulSandboxBashStdout(textBlocks, output.StructuredContent); ok {
			return harness.ToolResult{Text: stdout}
		}
	}
	var text strings.Builder
	var media []harness.ToolMedia
	for _, block := range output.Content {
		switch block.Type {
		case "text":
			if block.Text == nil {
				return harness.ToolResult{Text: "The tool returned content that this session cannot read.", Failed: true}
			}
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(*block.Text)
		case messagemedia.BlockImage:
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return harness.ToolResult{Text: "The tool returned an invalid or unsupported image.", Failed: true}
			}
			media = append(media, harness.ToolMedia{
				MediaType: image.MediaType,
				Data:      image.Data,
				SizeBytes: image.SizeBytes,
				Width:     image.Width,
				Height:    image.Height,
			})
		default:
			return harness.ToolResult{Text: "The tool returned content that this session cannot read.", Failed: true}
		}
	}
	value := text.String()
	if value == "" && len(media) == 0 {
		value = "(no output)"
		if failed {
			value = "The sandbox tool failed."
		}
	}
	return harness.ToolResult{Text: value, Media: media, Failed: failed}
}

func normalizeMCPToolResult(state string, rawJSON json.RawMessage, errMsg string) (harness.ToolResult, bool) {
	switch state {
	case db.HarnessMCPCallStateExpired:
		return harness.ToolResult{Text: "Tool call expired before completion. Remote tool outcome is unknown; verify external state before repeating operations with side effects.", Failed: true}, false
	case db.HarnessMCPCallStateCancelled:
		return harness.ToolResult{Text: "Tool call interrupted.", Failed: true}, false
	case db.HarnessMCPCallStateLost:
		return harness.ToolResult{Text: "Remote tool outcome is unknown. Verify external state before repeating operations with side effects.", Failed: true}, false
	case db.HarnessMCPCallStateAuthFailed:
		return harness.ToolResult{Text: "MCP server authentication failed during tool execution.", Failed: true}, false
	case db.HarnessMCPCallStateConnectionFailed:
		if msg := strings.ReplaceAll(errMsg, "\x00", ""); msg != "" {
			return harness.ToolResult{Text: "MCP tool call failed: " + msg, Failed: true}, false
		}
		return harness.ToolResult{Text: "MCP server connection failed during tool execution.", Failed: true}, false
	}
	if len(rawJSON) == 0 {
		if state != db.HarnessMCPCallStateSucceeded {
			return harness.ToolResult{Text: cmp.Or(strings.ReplaceAll(errMsg, "\x00", ""), "The MCP tool failed."), Failed: true}, false
		}
		return harness.ToolResult{Text: "(no output)"}, false
	}
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
		IsError           bool                     `json:"isError"`
	}
	if err := json.Unmarshal(rawJSON, &output); err != nil {
		return harness.ToolResult{Text: "The MCP tool result could not be read. Verify external state before repeating operations with side effects.", Failed: true}, false
	}
	var text strings.Builder
	var media []harness.ToolMedia
	hasText := false
	for _, block := range output.Content {
		switch block.Type {
		case "audio", "resource", "resource_link":
			return harness.ToolResult{Text: "MCP tool returned unsupported non-text content. The remote call completed and was not retried.", Failed: true}, false
		case messagemedia.BlockImage:
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return harness.ToolResult{Text: "MCP tool returned an invalid or unsupported image. The remote call completed and was not retried.", Failed: true}, false
			}
			media = append(media, harness.ToolMedia{
				MediaType: image.MediaType,
				Data:      image.Data,
				SizeBytes: image.SizeBytes,
				Width:     image.Width,
				Height:    image.Height,
			})
		case "text":
			if block.Text == nil {
				continue
			}
			if hasText && text.Len() > 0 {
				text.WriteByte('\n')
			}
			hasText = true
			text.WriteString(*block.Text)
		}
	}
	value := text.String()
	if !hasText && len(media) == 0 && len(output.StructuredContent) > 0 && string(output.StructuredContent) != "null" {
		value = string(output.StructuredContent)
	}
	value = strings.ReplaceAll(value, "\x00", "")
	failed := state != db.HarnessMCPCallStateSucceeded || output.IsError
	if value == "" && !hasText && len(media) == 0 {
		if failed {
			value = cmp.Or(strings.ReplaceAll(errMsg, "\x00", ""), "The MCP tool failed.")
		} else {
			value = "(no output)"
		}
	}
	return harness.ToolResult{Text: value, Media: media, Failed: failed}, true
}
