package codesessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/toolpolicy"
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
		return enabledMatch && harnessPermissionAllowsExecution(permission, decision), nil
	}
	policies, err := s.currentRuntimeToolsets(ctx, code, "")
	if err != nil {
		return false, err
	}
	enabled := s.builtinTools().runtimeTools(policies)
	permission := resolveAgentToolPermission(policies, name)
	enabledMatch := slices.ContainsFunc(enabled, func(alias string) bool { return managedAgentToolName(alias) == name })
	return enabledMatch && harnessPermissionAllowsExecution(permission, decision), nil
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
		if next() == nil {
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
	PublishHarnessToolResult(context.Context, db.CodeSession, db.HarnessTurnLease, HarnessToolOutcome) error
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

func (h *Handler) executeHarnessToolCompletion(
	ctx context.Context,
	code db.CodeSession,
	scope db.SandboxToolCallScope,
	tool db.HarnessTool,
	lease db.HarnessTurnLease,
) (sessioncontract.HarnessToolResult, bool, error) {
	switch harnessCompletionPool(tool.Name) {
	case harness.ToolPoolControl:
		if tool.Name == sessioncontract.HarnessSkillTool {
			res, err := h.harnessSkillOutcome(ctx, code, lease, tool)
			return res, false, err
		}
		if isHarnessDelegationTool(tool.Name) {
			res, started, err := h.harnessDelegationOutcome(ctx, code, lease, tool)
			return res, started, err
		}
		return sessioncontract.HarnessToolResult{
			Text:   "Unsupported control tool.",
			Failed: true,
		}, false, nil
	case harness.ToolPoolHost:
		res, err := h.harnessWebToolOutcome(ctx, code, scope, tool)
		return res, false, err
	default:
		res, err := h.harnessToolOutcome(ctx, code, scope, tool)
		return res, false, err
	}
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
	result, parked, err := h.executeHarnessToolCompletion(ctx, code, scope, tool, lease)
	if err != nil {
		return err
	}
	if parked {
		return nil
	}
	settled := newHarnessToolOutcome(scope.ThreadID, tool, result)
	if err := sink.PublishHarnessToolResult(ctx, code, lease, settled); err != nil {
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
	event := maevents.NewToolResultEvent(stablePublicEventID(codeSessionID, harness.ToolResultID(tool.UUID)), maevents.ToolUseEventID(codeSessionID, tool.CallID, threadID), tool.Name, result)
	event.OwnerThreadID = threadID
	return json.Marshal(event)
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
		if call.CancelReason != nil && *call.CancelReason == "deadline" {
			return harnessSandboxDeadlineResult(ctx, call, spillStore, sessionExternalID)
		}
		result.Text = "Tool call interrupted."
	case "lost":
		result.Text = "Remote tool outcome is unknown. Verify external state before repeating operations with side effects."
	default:
		if ctx == nil {
			ctx = context.Background()
		}
		normalized := normalizeSandboxToolResult(call)
		normalized.Text = applyHarnessToolOutputLimit(ctx, call.ToolName, call.UUID, sandboxResultText(normalized.Text), spillStore, sessionExternalID)
		return normalized
	}
	return result
}

func harnessSandboxContent(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return harnessSandboxResultWithSpill(context.Background(), call, nil, "")
}

func normalizeSandboxToolResult(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
		IsError           bool                     `json:"isError"`
	}
	if len(call.Result) > 0 && json.Unmarshal(call.Result, &output) != nil {
		return sessioncontract.HarnessToolResult{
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
			return sessioncontract.HarnessToolResult{Text: stdout}
		}
	}
	blocks, stripped := filterSandboxBashSummaryBlocks(call.ToolName, output.Content, output.StructuredContent)
	var text strings.Builder
	var media []sessioncontract.HarnessToolMedia
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text == nil {
				return sessioncontract.HarnessToolResult{Text: "The tool returned content that this session cannot read.", Failed: true}
			}
			if text.Len() > 0 {
				text.WriteByte('\n')
			}
			text.WriteString(*block.Text)
		case messagemedia.BlockImage:
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return sessioncontract.HarnessToolResult{Text: "The tool returned an invalid or unsupported image.", Failed: true}
			}
			media = append(media, sessioncontract.HarnessToolMedia{
				MediaType: image.MediaType,
				Data:      image.Data,
				SizeBytes: image.SizeBytes,
				Width:     image.Width,
				Height:    image.Height,
			})
		default:
			return sessioncontract.HarnessToolResult{Text: "The tool returned content that this session cannot read.", Failed: true}
		}
	}
	value := text.String()
	if stripped {
		value = appendMissingSandboxBashDiagnostics(value, output.StructuredContent)
	}
	if value == "" && len(media) == 0 {
		value = "(no output)"
		if failed {
			value = "The sandbox tool failed."
		}
	}
	return sessioncontract.HarnessToolResult{Text: value, Media: media, Failed: failed}
}

func isSandboxBashExecutionSummary(structured json.RawMessage) bool {
	var summary struct {
		Stdout *string `json:"stdout"`
		Status string  `json:"status"`
	}
	return json.Unmarshal(structured, &summary) == nil && summary.Stdout != nil && summary.Status != ""
}

func filterSandboxBashSummaryBlocks(toolName string, blocks []harnessRawContentBlock, structured json.RawMessage) ([]harnessRawContentBlock, bool) {
	if toolName != "bash" || len(blocks) < 2 || !isSandboxBashExecutionSummary(structured) {
		return blocks, false
	}
	filtered := make([]harnessRawContentBlock, 0, len(blocks))
	removed := false
	hasNonSummaryText := false
	for _, block := range blocks {
		if block.Type == "text" && matchesSandboxExecutionSummary(ModelRequestContent{Type: block.Type, Text: block.Text}, structured) {
			removed = true
			continue
		}
		if block.Type == "text" {
			hasNonSummaryText = true
		}
		filtered = append(filtered, block)
	}
	if !removed || !hasNonSummaryText {
		return blocks, false
	}
	return filtered, true
}

func harnessSandboxDeadlineResult(ctx context.Context, call db.SandboxToolCall, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	if ctx == nil {
		ctx = context.Background()
	}
	partial := extractSandboxPartialText(call)
	if partial != "" {
		partial = applyHarnessToolOutputLimit(ctx, call.ToolName, call.UUID, sandboxResultText(partial), spillStore, sessionExternalID)
	}
	elapsed := sandboxCallElapsed(call)
	limitSeconds := sandboxTimeoutLimitSeconds(call)
	notice := formatSandboxTimeoutNotice(call.ToolName, elapsed, limitSeconds)
	if partial == "" {
		return sessioncontract.HarnessToolResult{Text: notice, Failed: true}
	}
	return sessioncontract.HarnessToolResult{Text: partial + "\n" + notice, Failed: true}
}

func extractSandboxPartialText(call db.SandboxToolCall) string {
	if len(call.Result) == 0 {
		return ""
	}
	var output struct {
		Content           []harnessRawContentBlock `json:"content"`
		StructuredContent json.RawMessage          `json:"structuredContent"`
	}
	if json.Unmarshal(call.Result, &output) != nil {
		return ""
	}
	blocks, stripped := filterSandboxBashSummaryBlocks(call.ToolName, output.Content, output.StructuredContent)
	var text strings.Builder
	for _, block := range blocks {
		if block.Type != "text" || block.Text == nil {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(*block.Text)
	}
	value := text.String()
	if stripped {
		value = appendMissingSandboxBashDiagnostics(value, output.StructuredContent)
	}
	if value == "" && isSandboxBashExecutionSummary(output.StructuredContent) {
		var summary struct {
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		}
		if json.Unmarshal(output.StructuredContent, &summary) == nil {
			parts := make([]string, 0, 2)
			if summary.Stdout != "" {
				parts = append(parts, summary.Stdout)
			}
			if summary.Stderr != "" {
				parts = append(parts, summary.Stderr)
			}
			value = strings.Join(parts, "\n")
		}
	}
	return value
}

func sandboxCallElapsed(call db.SandboxToolCall) time.Duration {
	if call.CreatedAt.IsZero() {
		return 0
	}
	end := call.UpdatedAt
	if call.FinishedAt != nil && !call.FinishedAt.IsZero() {
		end = *call.FinishedAt
	}
	if end.IsZero() || end.Before(call.CreatedAt) {
		return 0
	}
	return end.Sub(call.CreatedAt)
}

func sandboxTimeoutLimitSeconds(call db.SandboxToolCall) int64 {
	if call.ToolName == "bash" {
		var args struct {
			Timeout int64 `json:"timeout"`
		}
		if len(call.Input) > 0 && json.Unmarshal(call.Input, &args) == nil && args.Timeout > 0 {
			return min(args.Timeout, 600)
		}
		return 120
	}
	if call.TimeoutMS != nil && *call.TimeoutMS > 0 {
		return max(1, *call.TimeoutMS/1000)
	}
	return 0
}

func formatSandboxTimeoutNotice(toolName string, elapsed time.Duration, limitSeconds int64) string {
	var detail string
	switch {
	case elapsed > 0 && limitSeconds > 0:
		detail = fmt.Sprintf(" after %s (limit %ds)", formatElapsedDuration(elapsed), limitSeconds)
	case elapsed > 0:
		detail = fmt.Sprintf(" after %s", formatElapsedDuration(elapsed))
	case limitSeconds > 0:
		detail = fmt.Sprintf(" (limit %ds)", limitSeconds)
	}
	if toolName == "bash" {
		return fmt.Sprintf("[Tool call timed out%s; process terminated. For long-running commands, pass a larger timeout (up to 600s) or on_timeout=\"background\".]", detail)
	}
	return fmt.Sprintf("[Tool call timed out%s.]", detail)
}

func formatElapsedDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	minutes := int64(d / time.Minute)
	rem := d - time.Duration(minutes)*time.Minute
	return fmt.Sprintf("%dm%.1fs", minutes, rem.Seconds())
}

func appendMissingSandboxBashDiagnostics(text string, structured json.RawMessage) string {
	var diagnostics struct {
		Error       string `json:"error"`
		StdoutError string `json:"stdout_error"`
		StderrError string `json:"stderr_error"`
		TimedOut    bool   `json:"timed_out"`
	}
	if json.Unmarshal(structured, &diagnostics) != nil {
		return text
	}
	for _, msg := range []string{diagnostics.Error, diagnostics.StdoutError, diagnostics.StderrError} {
		if msg == "" || strings.Contains(text, msg) {
			continue
		}
		if text != "" {
			text += "\n"
		}
		text += "[execution error: " + msg + "]"
	}
	if diagnostics.TimedOut && !strings.Contains(text, "timed out") && !strings.Contains(text, "on_timeout") {
		if text != "" {
			text += "\n"
		}
		text += `[execution timed out; pass a larger timeout (up to 600s) or on_timeout="background" for long commands]`
	}
	return text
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
