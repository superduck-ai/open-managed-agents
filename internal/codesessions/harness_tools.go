package codesessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/tools/executor"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func harnessSandboxToolsForSnapshot(snapshot json.RawMessage, includeConfirmation bool) ([]sandboxtools.Definition, error) {
	policies, err := runtimeRootToolsets(snapshot)
	if err != nil {
		return nil, err
	}
	return harnessSandboxDefinitions(policies, includeConfirmation)
}

func HarnessSandboxTools(session db.Session) ([]sandboxtools.Definition, error) {
	return harnessSandboxToolsForSnapshot(session.AgentSnapshot, false)
}

func harnessSandboxDefinitions(policies []toolPermissionToolset, includeConfirmation bool) ([]sandboxtools.Definition, error) {
	definitions, err := sandboxtools.Definitions()
	if err != nil {
		return nil, err
	}
	enabled := (builtinToolCatalog{}).runtimeTools(policies)
	var allowed []sandboxtools.Definition
	for _, tool := range definitions {
		if slices.Contains(enabled, tool.Name) && (includeConfirmation || resolveAgentToolPermission(policies, tool.RemoteName) == resolvedToolPermissionAllow) {
			allowed = append(allowed, tool)
		}
	}
	return allowed, nil
}

func HarnessModelTools(session db.Session) ([]sandboxtools.Definition, error) {
	policies, err := runtimeRootToolsets(session.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	tools, err := harnessSandboxDefinitions(policies, true)
	if err != nil {
		return nil, err
	}
	tools = append(tools, harnessWebToolDefinitions(policies, true)...)
	if resolveAgentToolPermission(policies, "ask_user_question") != resolvedToolPermissionDeny {
		tools = append(tools, sandboxtools.Definition{
			Name:        sessioncontract.HarnessAskUserQuestion,
			Description: "Ask the user a concise question when you need confirmation, a choice, or missing information before proceeding. Wait for their answer before continuing.",
			InputSchema: json.RawMessage(`{
    "type": "object",
    "required": ["questions"],
    "properties": {
     "questions": {
      "type": "array", "minItems": 1,
      "items": {
       "type": "object",
       "required": ["id", "question"],
       "properties": {
        "id": {"type": "string", "description": "Stable unique question id, echoed in the answer."},
        "header": {"type": "string", "description": "Optional short heading for the question."},
        "question": {"type": "string", "description": "The specific question to ask the user."},
        "options": {
         "type": "array",
         "description": "Optional choices. Put a recommended choice first and append (Recommended) to its label.",
         "items": {
          "type": "object", "required": ["label"],
          "properties": {"label": {"type": "string"}, "description": {"type": "string"}}
         }
        },
        "multi_select": {"type": "boolean", "description": "Whether more than one option may be selected. Defaults to false."}
       }
      }
     }
    }
   }`),
		})
	}
	return tools, nil
}

func harnessPermissionAllowsExecution(permission resolvedToolPermission, decision string) bool {
	switch decision {
	case "allow":
		return permission == resolvedToolPermissionAllow || permission == resolvedToolPermissionAsk || permission == resolvedToolPermissionAuto
	case "":
		return permission == resolvedToolPermissionAllow
	default:
		return false
	}
}

func (s *Service) harnessSandboxToolAllowed(ctx context.Context, code db.CodeSession, thread, name string, decision string) (bool, error) {
	if !isSandboxToolName(name) || code.SessionExternalID == "" {
		return false, nil
	}
	if thread != "" && thread != "root" {
		child, err := s.db.GetSessionThread(ctx, code.WorkspaceUUID, code.SessionExternalID, thread)
		if err != nil {
			return false, err
		}
		if child.Status != "running" || child.ArchivedAt != nil || child.ParentThreadUUID == nil {
			return false, nil
		}
		policies, err := runtimeRootToolsets(child.AgentSnapshot)
		if err != nil {
			return false, err
		}
		enabled := s.builtinTools().runtimeTools(policies)
		permission := resolveAgentToolPermission(policies, name)
		enabledMatch := slices.ContainsFunc(enabled, func(alias string) bool { return managedAgentToolName(alias) == name })
		return checkHarnessToolExecutionGuard(ctx, name, harness.ToolPoolSandbox, permission, decision, enabledMatch), nil
	}
	policies, err := s.currentRuntimeToolsets(ctx, code, "")
	if err != nil {
		return false, err
	}
	enabled := s.builtinTools().runtimeTools(policies)
	permission := resolveAgentToolPermission(policies, name)
	enabledMatch := slices.ContainsFunc(enabled, func(alias string) bool { return managedAgentToolName(alias) == name })
	return checkHarnessToolExecutionGuard(ctx, name, harness.ToolPoolSandbox, permission, decision, enabledMatch), nil
}

func (h *Handler) WaitHarnessToolBatch(ctx context.Context, lease db.HarnessTurnLease, taskUUID, fallbackMessageID string, wait time.Duration) (bool, error) {
	messageID, ready, err := h.db.HarnessToolBatchReady(ctx, lease.Ref, taskUUID)
	if err != nil {
		return false, err
	}
	if ready {
		return true, nil
	}
	if messageID == "" {
		messageID = fallbackMessageID
	}
	subject := "oma.harness.batch.v1." + lease.Ref.SessionUUID + "." + lease.Ref.EffectiveThreadUUID() + "." + messageID + ".done"
	next, closeWait := h.toolCallWake(ctx, []string{subject}, wait)
	defer closeWait()
	for {
		_, ready, err = h.db.HarnessToolBatchReady(ctx, lease.Ref, taskUUID)
		if err != nil {
			return false, err
		}
		if ready {
			return true, nil
		}
		if !next() {
			_, ready, err = h.db.HarnessToolBatchReady(ctx, lease.Ref, taskUUID)
			if err != nil {
				return false, err
			}
			return ready, nil
		}
	}
}

func harnessToolTimeout(name string, input json.RawMessage) int64 {
	if name != "bash" {
		return 180000
	}
	var args struct {
		Timeout int64 `json:"timeout"`
	}
	if err := json.Unmarshal(input, &args); err != nil || args.Timeout <= 0 {
		args.Timeout = 120
	}
	return min(args.Timeout, 600)*1000 + 30000
}

type harnessToolResultSink interface {
	PublishHarnessToolResult(context.Context, db.CodeSession, db.HarnessTurnLease, string, sessioncontract.HarnessToolResult, json.RawMessage) error
}

type harnessToolResultEvent struct {
	ID            string                `json:"id"`
	Type          string                `json:"type"`
	ToolUseID     string                `json:"tool_use_id"`
	Content       []ModelRequestContent `json:"content"`
	IsError       bool                  `json:"is_error"`
	ProcessedAt   time.Time             `json:"processed_at,omitzero"`
	OwnerThreadID string                `json:"_owner_session_thread_id,omitempty"`
}

func (h *Handler) CompleteHarnessTool(ctx context.Context, claim db.HarnessTurnClaim) error {
	activeTool, err := h.db.ActiveHarnessTool(ctx, claim.Lease.Ref, claim.Task.UUID, claim.Lease.Epoch)
	if err != nil {
		return err
	}
	threadID := "root"
	if claim.Subagent != nil && claim.Subagent.ExternalID != "" {
		threadID = claim.Subagent.ExternalID
	} else if child, err := h.db.HarnessSubagent(ctx, claim.Lease); err != nil {
		return err
	} else if child != nil {
		threadID = child.ExternalID
	}
	scope := db.SandboxToolCallScope{
		OrganizationUUID: claim.Lease.Ref.OrganizationUUID,
		WorkspaceUUID:    claim.Lease.Ref.WorkspaceUUID,
		CodeSessionID:    claim.CodeSession.ExternalID,
		WorkerEpoch:      claim.Lease.Epoch,
		ThreadID:         threadID,
		CallID:           activeTool.UUID,
	}
	return h.completeHarnessTool(ctx, scope, activeTool, claim.Lease)
}

type harnessCompletionRequestKey struct{}

type harnessCompletionRequest struct {
	handler *Handler
	code    db.CodeSession
	scope   db.SandboxToolCallScope
	tool    db.HarnessTool
	lease   db.HarnessTurnLease
}

var (
	defaultHarnessCompleteExecutorOnce sync.Once
	defaultHarnessCompleteExecutor     *executor.Executor
)

func harnessCompleteExecutorInstance() *executor.Executor {
	defaultHarnessCompleteExecutorOnce.Do(func() {
		defaultHarnessCompleteExecutor = buildHarnessCompleteExecutor()
	})
	return defaultHarnessCompleteExecutor
}

func buildHarnessCompleteExecutor() *executor.Executor {
	exec, _ := executor.New(executor.Config{
		Runners: []tools.PoolRunner{
			tools.NewPoolRunner(harness.ToolPoolControl, func(ctx context.Context, callExec harness.ToolExecution) (tools.DispatchResult, error) {
				req, ok := ctx.Value(harnessCompletionRequestKey{}).(harnessCompletionRequest)
				if !ok {
					return tools.DispatchResult{}, db.ErrInvalidState
				}
				if req.tool.Name == sessioncontract.HarnessSkillTool {
					res, err := req.handler.harnessSkillOutcome(ctx, req.code, req.lease, req.tool)
					if err != nil {
						return tools.DispatchResult{}, err
					}
					return tools.ImmediateResultSkipPost(fromSessionContractToolResult(callExec.Call.ID, res)), nil
				}
				if isHarnessDelegationTool(req.tool.Name) {
					res, started, err := req.handler.harnessDelegationOutcome(ctx, req.code, req.lease, req.tool)
					if err != nil {
						return tools.DispatchResult{}, err
					}
					if started {
						return tools.ParkedResult(tools.PendingSubagent, ""), nil
					}
					return tools.ImmediateResultSkipPost(fromSessionContractToolResult(callExec.Call.ID, res)), nil
				}
				return tools.ImmediateResultSkipPost(harness.ToolResult{
					CallID: callExec.Call.ID,
					Text:   "Unsupported control tool.",
					Failed: true,
				}), nil
			}),
			tools.NewPoolRunner(harness.ToolPoolHost, func(ctx context.Context, callExec harness.ToolExecution) (tools.DispatchResult, error) {
				req, ok := ctx.Value(harnessCompletionRequestKey{}).(harnessCompletionRequest)
				if !ok {
					return tools.DispatchResult{}, db.ErrInvalidState
				}
				res, err := req.handler.harnessWebToolOutcome(ctx, req.code, req.scope, req.tool)
				if err != nil {
					return tools.DispatchResult{}, err
				}
				return tools.ImmediateResultSkipPost(fromSessionContractToolResult(callExec.Call.ID, res)), nil
			}),
			tools.NewPoolRunner(harness.ToolPoolSandbox, func(ctx context.Context, callExec harness.ToolExecution) (tools.DispatchResult, error) {
				req, ok := ctx.Value(harnessCompletionRequestKey{}).(harnessCompletionRequest)
				if !ok {
					return tools.DispatchResult{}, db.ErrInvalidState
				}
				res, err := req.handler.harnessToolOutcome(ctx, req.code, req.scope, req.tool)
				if err != nil {
					return tools.DispatchResult{}, err
				}
				return tools.ImmediateResultSkipPost(fromSessionContractToolResult(callExec.Call.ID, res)), nil
			}),
		},
	})
	return exec
}

func harnessCompletionPool(toolName string) harness.ToolPool {
	if toolName == sessioncontract.HarnessSkillTool || isHarnessDelegationTool(toolName) {
		return harness.ToolPoolControl
	}
	if isWebToolName(managedAgentToolName(toolName)) {
		return harness.ToolPoolHost
	}
	return harness.ToolPoolSandbox
}

func (h *Handler) completeHarnessTool(ctx context.Context, scope db.SandboxToolCallScope, tool db.HarnessTool, lease db.HarnessTurnLease) error {
	sink, ok := h.service.sink.(harnessToolResultSink)
	if !ok {
		return db.ErrInvalidState
	}
	code, found, err := h.db.GetScopedCodeSession(ctx, scope.OrganizationUUID, scope.WorkspaceUUID, scope.CodeSessionID)
	if err != nil {
		return err
	}
	if !found {
		return db.ErrNotFound
	}
	execCtx := context.WithValue(ctx, harnessCompletionRequestKey{}, harnessCompletionRequest{
		handler: h,
		code:    code,
		scope:   scope,
		tool:    tool,
		lease:   lease,
	})
	outcome, err := harnessCompleteExecutorInstance().Execute(execCtx, harness.ToolExecution{
		ThreadID: harness.ThreadID(lease.Ref.EffectiveThreadUUID()),
		Call: harness.ToolCall{
			ID:        harness.ToolCallID(tool.CallID),
			Name:      tool.Name,
			Arguments: string(tool.Arguments),
		},
		Pool: harnessCompletionPool(tool.Name),
	})
	if err != nil {
		return err
	}
	if outcome.Kind == tools.DispatchParked {
		return nil
	}
	result := toSessionContractToolResult(outcome.Outcome.Result)
	var payload json.RawMessage
	if tool.Name != sessioncontract.HarnessSkillTool {
		payload, err = marshalHarnessToolResultPayload(scope.CodeSessionID, scope.ThreadID, tool, result)
		if err != nil {
			return err
		}
	}
	if err := sink.PublishHarnessToolResult(ctx, code, lease, tool.UUID, result, payload); err != nil {
		return err
	}
	h.emitCompletedHarnessToolSpan(ctx, code, scope, lease, tool, result)
	return nil
}

func marshalHarnessToolResultPayload(codeSessionID, scopeThreadID string, tool db.HarnessTool, result sessioncontract.HarnessToolResult) (json.RawMessage, error) {
	threadID := scopeThreadID
	if threadID == "root" {
		threadID = ""
	}
	if sessioncontract.IsMCPToolName(tool.Name) {
		return marshalHarnessMCPToolResultPayload(codeSessionID, threadID, tool, result)
	}
	return json.Marshal(harnessToolResultEvent{
		ID:   stablePublicEventID(codeSessionID, tool.UUID+":result"),
		Type: "agent.tool_result", ToolUseID: maevents.ToolUseEventID(codeSessionID, tool.CallID, threadID), OwnerThreadID: threadID,
		Content: harnessToolResultContent(result), IsError: result.Failed,
	})
}

type harnessRawContentBlock struct {
	Type     string               `json:"type"`
	Text     *string              `json:"text"`
	Data     *string              `json:"data"`
	MimeType string               `json:"mimeType"`
	Source   *messagemedia.Source `json:"source"`
}

func extractHarnessImageBlock(block harnessRawContentBlock) (sessioncontract.HarnessToolMedia, bool) {
	var rawData, mediaType string
	if block.Data != nil {
		rawData = *block.Data
		mediaType = block.MimeType
	} else if block.Source != nil && block.Source.Type == messagemedia.SourceBase64 {
		rawData = block.Source.Data
		mediaType = block.Source.MediaType
	}
	if rawData == "" {
		return sessioncontract.HarnessToolMedia{}, false
	}
	decoded, err := base64.StdEncoding.DecodeString(rawData)
	if err != nil || len(decoded) == 0 || len(decoded) > sessioncontract.HarnessToolMediaMaxBytes {
		return sessioncontract.HarnessToolMedia{}, false
	}
	detected, width, height, ok := brainattachments.DetectImageMetadata(decoded)
	if !ok {
		return sessioncontract.HarnessToolMedia{}, false
	}
	if mediaType == "" {
		mediaType = detected
	}
	if !messagemedia.SupportedMediaType(messagemedia.BlockImage, mediaType) || !messagemedia.ContentMatches(mediaType, decoded) {
		return sessioncontract.HarnessToolMedia{}, false
	}
	return sessioncontract.HarnessToolMedia{
		MediaType: mediaType,
		Data:      base64.StdEncoding.EncodeToString(decoded),
		SizeBytes: int64(len(decoded)),
		Width:     width,
		Height:    height,
	}, true
}

func harnessToolResultContent(result sessioncontract.HarnessToolResult) []ModelRequestContent {
	content := make([]ModelRequestContent, 0, len(result.Media)+1)
	if result.Text != "" || len(result.Media) == 0 {
		text := result.Text
		content = append(content, ModelRequestContent{Type: "text", Text: &text})
	}
	for _, media := range result.Media {
		if media.Data == "" || media.MediaType == "" {
			continue
		}
		content = append(content, ModelRequestContent{
			Type: messagemedia.BlockImage,
			Source: &messagemedia.Source{
				Type:      messagemedia.SourceBase64,
				MediaType: media.MediaType,
				Data:      media.Data,
			},
		})
	}
	return content
}

func (h *Handler) harnessToolOutcome(ctx context.Context, code db.CodeSession, scope db.SandboxToolCallScope, tool db.HarnessTool) (sessioncontract.HarnessToolResult, error) {
	if tool.Decision == "deny" {
		message := "The user denied this tool call."
		if tool.DenyMessage != "" {
			message = "The user denied this tool call: " + tool.DenyMessage
		}
		return sessioncontract.HarnessToolResult{Text: message, Failed: true}, nil
	}
	call, err := h.db.GetSandboxToolCall(ctx, scope)
	if errors.Is(err, db.ErrNotFound) {
		allowed, err := h.service.harnessSandboxToolAllowed(ctx, code, scope.ThreadID, managedAgentToolName(tool.Name), tool.Decision)
		if err != nil {
			return sessioncontract.HarnessToolResult{}, err
		}
		if allowed {
			return sessioncontract.HarnessToolResult{}, db.ErrToolCallConflict
		}
		return sessioncontract.HarnessToolResult{Text: "Tool call is no longer allowed by the session policy.", Failed: true}, nil
	}
	if err != nil {
		return sessioncontract.HarnessToolResult{}, err
	}
	if !toolCallDone(call.State) {
		return sessioncontract.HarnessToolResult{}, db.ErrToolCallConflict
	}
	if err := h.restoreToolCallResult(ctx, &call); err != nil {
		return sessioncontract.HarnessToolResult{}, err
	}
	return harnessSandboxResultWithSpill(ctx, call, h.toolSpillStore(code), code.SessionExternalID), nil
}

func harnessSandboxResult(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return harnessSandboxResultWithSpill(context.Background(), call, nil, "")
}

func harnessSandboxResultWithSpill(ctx context.Context, call db.SandboxToolCall, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	result := sessioncontract.HarnessToolResult{Failed: true}
	switch call.State {
	case "expired":
		result.Text = "Tool call expired before execution."
	case "cancelled":
		result.Text = "Tool call interrupted."
	case "lost":
		result.Text = "Remote tool outcome is unknown. Verify external state before repeating operations with side effects."
	default:
		return runSandboxResultPipelineWithSpill(ctx, call, spillStore, sessionExternalID)
	}
	return result
}

func harnessSandboxContent(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return runSandboxResultPipeline(call)
}

func successfulSandboxBashStdout(content []ModelRequestContent, structured json.RawMessage) (string, bool) {
	if len(content) < 1 || len(content) > 2 || content[0].Type != "text" || content[0].Text == nil {
		return "", false
	}
	var summary struct {
		Stdout          *string `json:"stdout"`
		Stderr          *string `json:"stderr"`
		ExitCode        *int    `json:"exit_code"`
		Status          string  `json:"status"`
		TimedOut        *bool   `json:"timed_out"`
		Cancelled       *bool   `json:"cancelled"`
		StdoutTruncated *bool   `json:"stdout_truncated"`
		StderrTruncated *bool   `json:"stderr_truncated"`
		StdoutError     string  `json:"stdout_error"`
		StderrError     string  `json:"stderr_error"`
		Error           string  `json:"error"`
		RawOutput       *string `json:"rawOutput"`
	}
	if json.Unmarshal(structured, &summary) != nil || summary.Stdout == nil || summary.Stderr == nil || summary.ExitCode == nil {
		return "", false
	}
	if summary.Status != "completed" || *summary.ExitCode != 0 || *summary.Stderr != "" || summary.StdoutError != "" ||
		summary.StderrError != "" || summary.Error != "" || summary.RawOutput != nil {
		return "", false
	}
	for _, flag := range []*bool{summary.TimedOut, summary.Cancelled, summary.StdoutTruncated, summary.StderrTruncated} {
		if flag == nil || *flag {
			return "", false
		}
	}
	stdout, preview := *summary.Stdout, *content[0].Text
	if preview != stdout && !(stdout == "" && preview == "(no output)") {
		return "", false
	}
	if len(content) == 2 && !matchesSandboxExecutionSummary(content[1], structured) {
		return "", false
	}
	return stdout, true
}

func matchesSandboxExecutionSummary(block ModelRequestContent, structured json.RawMessage) bool {
	if block.Type != "text" || block.Text == nil {
		return false
	}
	var preview, summary any
	return json.Unmarshal([]byte(*block.Text), &preview) == nil &&
		json.Unmarshal(structured, &summary) == nil && reflect.DeepEqual(preview, summary)
}
