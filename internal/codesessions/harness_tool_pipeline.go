package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools/executor"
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

type harnessSpillContextKey struct{}

type harnessSpillContext struct {
	store     toolpolicy.SpillStore
	sessionID string
}

type harnessMCPRawPayload struct {
	state   string
	rawJSON json.RawMessage
	errMsg  string
}

var (
	defaultHarnessToolExecutorOnce sync.Once
	defaultHarnessToolExecutor     *executor.Executor
)

func harnessToolExecutorInstance() *executor.Executor {
	defaultHarnessToolExecutorOnce.Do(func() {
		defaultHarnessToolExecutor = buildHarnessToolExecutor()
	})
	return defaultHarnessToolExecutor
}

func buildHarnessToolExecutor() *executor.Executor {
	pipeline, _ := tools.NewPipeline(tools.PipelineConfig{
		Pre: []harness.NamedToolPreMiddleware{{
			Name:     "oma-tool-permission",
			Priority: 100,
			Middleware: func(ctx context.Context, exec harness.ToolExecution, next harness.PreToolNext) (harness.PreToolDecision, error) {
				policy, ok := ctx.Value(harnessDispatchPolicyKey{}).(harnessDispatchPolicy)
				if !ok {
					return next(ctx, exec)
				}
				switch policy.permission {
				case resolvedToolPermissionDeny:
					return harness.PreToolDecision{Kind: harness.PreToolDeny, Code: "POLICY_DENY", Reason: "Tool call denied by session policy."}, nil
				case resolvedToolPermissionAsk:
					return harness.PreToolDecision{Kind: harness.PreToolAsk, Reason: "Tool call requires confirmation."}, nil
				default:
					return next(ctx, exec)
				}
			},
		}},
		Guards: []harness.NamedToolGuard{{
			Name: "oma-execution-policy",
			Guard: func(ctx context.Context, _ harness.ToolExecution) *harness.ToolGuardDenial {
				policy, ok := ctx.Value(harnessDispatchPolicyKey{}).(harnessDispatchPolicy)
				if !ok {
					return nil
				}
				if !policy.enabled || !harnessPermissionAllowsExecution(policy.permission, policy.decision) {
					return &harness.ToolGuardDenial{Code: "POLICY_DENY", Reason: "Tool call is no longer allowed by the session policy."}
				}
				return nil
			},
		}},
		Post: []harness.NamedToolPostMiddleware{
			{
				Name:     "oma-pool-result-normalize",
				Priority: 100,
				Middleware: func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
					switch exec.Pool {
					case harness.ToolPoolSandbox:
						call, ok := ctx.Value(harnessSandboxRawKey{}).(db.SandboxToolCall)
						if !ok {
							return next(ctx, exec, result)
						}
						normalized := normalizeSandboxToolResult(call)
						normalized.CallID = exec.Call.ID
						return next(ctx, exec, normalized)
					case harness.ToolPoolMCP:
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
					default:
						return next(ctx, exec, result)
					}
				},
			},
			{
				Name:     "oma-tool-output-limit",
				Priority: 200,
				Middleware: func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
					decision, err := next(ctx, exec, result)
					if err != nil {
						return decision, err
					}
					if exec.Pool != harness.ToolPoolSandbox && exec.Pool != harness.ToolPoolMCP {
						return decision, nil
					}
					if len(decision.Result.Text) > sessioncontract.HarnessToolResultMaxBytes {
						if spilled, ok := spillHarnessToolOutput(ctx, exec, decision.Result.Text); ok {
							decision.Result.Text = spilled
							return decision, nil
						}
						decision.Result.Text = toolpolicy.TruncateToolOutput(decision.Result.Text, sessioncontract.HarnessToolResultMaxBytes, 0, "\n[Tool result truncated]")
					}
					return decision, nil
				},
			},
		},
	})
	exec, _ := executor.New(executor.Config{Pipeline: pipeline})
	return exec
}

func evaluateHarnessToolBeforeDispatch(ctx context.Context, toolName string, pool harness.ToolPool, permission resolvedToolPermission) harness.PreToolDecision {
	policyCtx := context.WithValue(ctx, harnessDispatchPolicyKey{}, harnessDispatchPolicy{
		permission: permission,
		enabled:    true,
	})
	decision, err := harnessToolExecutorInstance().Evaluate(policyCtx, harness.ToolExecution{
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
	denial := harnessToolExecutorInstance().CheckGuards(policyCtx, harness.ToolExecution{
		Call: harness.ToolCall{Name: toolName},
		Pool: pool,
	})
	return denial == nil
}

func spillHarnessToolOutput(ctx context.Context, exec harness.ToolExecution, text string) (string, bool) {
	if strings.EqualFold(exec.Call.Name, "read") {
		return "", false
	}
	spillCtx, ok := ctx.Value(harnessSpillContextKey{}).(harnessSpillContext)
	if !ok || spillCtx.store == nil || spillCtx.sessionID == "" {
		return "", false
	}
	toolName := exec.Call.Name
	if toolName == "" {
		toolName = "tool"
	}
	ref, err := spillCtx.store.SaveText(ctx, toolpolicy.SaveTextSpill{
		Owner: toolpolicy.SpillOwner{SessionID: spillCtx.sessionID},
		Source: toolpolicy.SpillSource{
			Kind:     "tool",
			ToolName: toolName,
			CallID:   string(exec.Call.ID),
			Label:    "result",
		},
		SuggestedName: toolName + ".txt",
		Content:       text,
	})
	if err != nil {
		return "", false
	}
	return toolpolicy.FormatSpilledText(text, sessioncontract.HarnessToolResultSpillPreviewMaxBytes, ref)
}

func runSandboxResultPipeline(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return runSandboxResultPipelineWithSpill(context.Background(), call, nil, "")
}

func runSandboxResultPipelineWithSpill(ctx context.Context, call db.SandboxToolCall, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, harnessSandboxRawKey{}, call)
	if spillStore != nil && sessionExternalID != "" {
		ctx = context.WithValue(ctx, harnessSpillContextKey{}, harnessSpillContext{
			store:     spillStore,
			sessionID: sessionExternalID,
		})
	}
	outcome := harnessToolExecutorInstance().Settle(ctx, harness.ToolExecution{
		Call: harness.ToolCall{ID: harness.ToolCallID(call.UUID), Name: call.ToolName},
		Pool: harness.ToolPoolSandbox,
	}, harness.ToolResult{})
	return toSessionContractToolResult(outcome.Result)
}

func truncateHarnessMCPOutput(value string) string {
	return toolpolicy.TruncateToolOutput(value, sessioncontract.HarnessToolResultMaxBytes, 0, "\n[Tool result truncated]")
}

func runMCPResultPipeline(state string, rawJSON json.RawMessage, errMsg string) sessioncontract.HarnessToolResult {
	return runMCPResultPipelineWithSpill(context.Background(), state, rawJSON, errMsg, "", "", nil, "")
}

func runMCPResultPipelineWithSpill(ctx context.Context, state string, rawJSON json.RawMessage, errMsg, toolName, callID string, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, harnessMCPRawKey{}, harnessMCPRawPayload{
		state:   state,
		rawJSON: rawJSON,
		errMsg:  errMsg,
	})
	if spillStore != nil && sessionExternalID != "" {
		ctx = context.WithValue(ctx, harnessSpillContextKey{}, harnessSpillContext{
			store:     spillStore,
			sessionID: sessionExternalID,
		})
	}
	outcome := harnessToolExecutorInstance().Settle(ctx, harness.ToolExecution{
		Call: harness.ToolCall{ID: harness.ToolCallID(callID), Name: toolName},
		Pool: harness.ToolPoolMCP,
	}, harness.ToolResult{})
	return toSessionContractToolResult(outcome.Result)
}

func fromSessionContractToolResult(callID harness.ToolCallID, result sessioncontract.HarnessToolResult) harness.ToolResult {
	var media []harness.ToolMedia
	if len(result.Media) > 0 {
		media = make([]harness.ToolMedia, len(result.Media))
		for i, item := range result.Media {
			media[i] = harness.ToolMedia{
				MediaType:        item.MediaType,
				Data:             item.Data,
				AttachmentSHA256: item.AttachmentSHA256,
				SizeBytes:        item.SizeBytes,
				Width:            item.Width,
				Height:           item.Height,
			}
		}
	}
	return harness.ToolResult{
		CallID: callID,
		Text:   result.Text,
		Media:  media,
		Failed: result.Failed,
	}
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
