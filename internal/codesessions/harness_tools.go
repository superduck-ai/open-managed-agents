package codesessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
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
		res, err := h.harnessToolOutcome(ctx, code, scope, tool, lease.Ref)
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

func (h *Handler) harnessToolOutcome(ctx context.Context, code db.CodeSession, scope db.SandboxToolCallScope, tool db.HarnessTool, ref db.HarnessTurnRef) (sessioncontract.HarnessToolResult, error) {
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
	return h.sandboxBatchResult(ctx, call, code, ref, tool.UUID), nil
}

func harnessSandboxResult(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return harnessSandboxResultWithSpill(context.Background(), call, nil, "")
}

func harnessSandboxResultWithSpill(ctx context.Context, call db.SandboxToolCall, spillStore toolpolicy.SpillStore, sessionExternalID string) sessioncontract.HarnessToolResult {
	return sandboxBudgetResult(ctx, call, spillStore, sessionExternalID, 0, nil)
}

func (h *Handler) sandboxBatchResult(ctx context.Context, call db.SandboxToolCall, code db.CodeSession, ref db.HarnessTurnRef, id string) sessioncontract.HarnessToolResult {
	return sandboxBudgetResult(ctx, call, h.toolSpillStore(code), code.SessionExternalID, ToolBatchShare(ctx, h.db, ref, id, len(call.Result)), h.logger)
}

func sandboxBudgetResult(ctx context.Context, call db.SandboxToolCall, spillStore toolpolicy.SpillStore, sessionExternalID string, budget int, logger *slog.Logger) sessioncontract.HarnessToolResult {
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
		output, summary, ok := parseSandboxToolRawOutput(call.Result)
		if !ok {
			result.Text = "The sandbox result could not be read. Verify external state before repeating operations with side effects."
			return result
		}
		projected := projectSandboxToolOutput(call, output, summary, false)
		text := projected.Body
		if text != "" {
			text = sandboxResultText(text)
			if projected.Failed || len(projected.Media) > 0 || summary.Status == "running" {
				budget = 0
			}
			if call.ToolName == "bash" && summary.isExecutionSummary() {
				text = limitBashBody(ctx, call, summary, text, spillStore, sessionExternalID, budget)
			} else {
				text = limitBatchText(ctx, call.ToolName, call.UUID, text, spillStore, sessionExternalID, budget)
			}
		}
		for _, footer := range projected.Footers {
			text = appendSandboxFooterLine(text, sandboxResultText(footer))
		}
		if text == "" && len(projected.Media) == 0 && !projected.PreserveEmptyOutput {
			text = "(no output)"
			if projected.Failed {
				text = "The sandbox tool failed."
			}
		}
		text = appendSlowToolWallTime(text, sandboxExecutionElapsed(call, summary))
		if logger != nil && call.ToolName == "bash" && summary.isExecutionSummary() {
			logger.InfoContext(ctx, "harness bash output", "call_uuid", call.UUID, "session_id", sessionExternalID, "original_bytes", summary.StdoutBytes+summary.StderrBytes, "manager_preview_bytes", len(projected.Body), "visible_bytes", len(text), "preview_bytes", summary.PreviewBytes, "inline_bytes", summary.InlineBytes, "batch_share_bytes", budget, "retained", summary.OutputFile != "", "elapsed_ms", sandboxExecutionElapsed(call, summary).Milliseconds())
		}
		return sessioncontract.HarnessToolResult{Text: text, Media: projected.Media, Failed: projected.Failed}
	}
	return result
}

func harnessSandboxContent(call db.SandboxToolCall) sessioncontract.HarnessToolResult {
	return harnessSandboxResultWithSpill(context.Background(), call, nil, "")
}

type sandboxToolRawOutput struct {
	Content           []harnessRawContentBlock `json:"content"`
	StructuredContent json.RawMessage          `json:"structuredContent"`
	IsError           bool                     `json:"isError"`
}

type sandboxBashSummary struct {
	OutputFile     string `json:"output_file"`
	StdoutFile     string `json:"stdout_file"`
	StderrFile     string `json:"stderr_file"`
	Signal         string `json:"signal"`
	StdoutBytes    int    `json:"stdout_bytes"`
	StderrBytes    int    `json:"stderr_bytes"`
	InlineBytes    int    `json:"inline_bytes"`
	PreviewBytes   int    `json:"preview_bytes"`
	CombinedBase64 string `json:"combined_base64"`

	Stdout          *string  `json:"stdout"`
	Stderr          *string  `json:"stderr"`
	ExitCode        *int     `json:"exit_code"`
	Status          string   `json:"status"`
	DurationMS      *float64 `json:"duration_ms"`
	TimedOut        *bool    `json:"timed_out"`
	Cancelled       *bool    `json:"cancelled"`
	StdoutTruncated *bool    `json:"stdout_truncated"`
	StderrTruncated *bool    `json:"stderr_truncated"`
	StdoutError     string   `json:"stdout_error"`
	StderrError     string   `json:"stderr_error"`
	Error           string   `json:"error"`
	RawOutput       *string  `json:"rawOutput"`
}

func (s sandboxBashSummary) isExecutionSummary() bool {
	return s.Stdout != nil && s.Status != ""
}

func (s sandboxBashSummary) isCleanSuccess() bool {
	if !s.isExecutionSummary() || s.Status != "completed" || s.ExitCode == nil || *s.ExitCode != 0 {
		return false
	}
	if s.Stderr == nil || *s.Stderr != "" || s.StdoutError != "" || s.StderrError != "" || s.Error != "" || s.RawOutput != nil {
		return false
	}
	for _, flag := range []*bool{s.TimedOut, s.Cancelled, s.StdoutTruncated, s.StderrTruncated} {
		if flag == nil || *flag {
			return false
		}
	}
	return true
}

type projectedSandboxOutput struct {
	Body                string
	Media               []sessioncontract.HarnessToolMedia
	Footers             []string
	Failed              bool
	PreserveEmptyOutput bool
}

func parseSandboxToolRawOutput(raw json.RawMessage) (sandboxToolRawOutput, sandboxBashSummary, bool) {
	var output sandboxToolRawOutput
	var summary sandboxBashSummary
	if len(raw) == 0 {
		return output, summary, true
	}
	if json.Unmarshal(raw, &output) != nil {
		return output, summary, false
	}
	if len(output.StructuredContent) > 0 {
		_ = json.Unmarshal(output.StructuredContent, &summary)
	}
	return output, summary, true
}

func projectSandboxToolOutput(call db.SandboxToolCall, output sandboxToolRawOutput, summary sandboxBashSummary, deadline bool) projectedSandboxOutput {
	failed := deadline || call.State != "succeeded" || output.IsError
	blocks := output.Content
	stripped := false
	isBashSummary := call.ToolName == "bash" && summary.isExecutionSummary() && summary.RawOutput == nil
	if isBashSummary {
		blocks, stripped = filterSandboxBashSummaryBlocks(output.Content, output.StructuredContent)
	}
	textBlocks, media, contentErr := extractSandboxContent(blocks, deadline)
	if contentErr != "" {
		return projectedSandboxOutput{Body: contentErr, Failed: true}
	}
	pureStdoutPreview := isBashSummary && len(textBlocks) > 0 && isPureStdoutPreview(textBlocks[0], *summary.Stdout)
	if !failed && summary.isCleanSuccess() && len(media) == 0 && len(textBlocks) == 1 && pureStdoutPreview && *summary.Stdout == "" {
		return projectedSandboxOutput{Body: "", PreserveEmptyOutput: true}
	}
	if stripped && pureStdoutPreview {
		body := *summary.Stdout
		if summary.Stderr != nil && *summary.Stderr != "" {
			body = appendSandboxSection(body, "stderr:\n"+*summary.Stderr)
		}
		for _, extra := range textBlocks[1:] {
			body = appendSandboxFooterLine(body, extra)
		}
		extraText := strings.Join(textBlocks[1:], "\n")
		return projectedSandboxOutput{
			Body:    body,
			Media:   media,
			Footers: collectSandboxBashFooters(summary, extraText, true, deadline),
			Failed:  failed,
		}
	}
	body := strings.Join(textBlocks, "\n")
	if deadline && body == "" && summary.isExecutionSummary() {
		body = *summary.Stdout
		if summary.Stderr != nil && *summary.Stderr != "" {
			body = appendSandboxSection(body, "stderr:\n"+*summary.Stderr)
		}
	}
	var footers []string
	if stripped {
		footers = collectSandboxBashFooters(summary, body, false, deadline)
	}
	return projectedSandboxOutput{
		Body:    body,
		Media:   media,
		Footers: footers,
		Failed:  failed,
	}
}

func extractSandboxContent(blocks []harnessRawContentBlock, deadline bool) ([]string, []sessioncontract.HarnessToolMedia, string) {
	var textBlocks []string
	var media []sessioncontract.HarnessToolMedia
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text == nil {
				if deadline {
					continue
				}
				return nil, nil, "The tool returned content that this session cannot read."
			}
			textBlocks = append(textBlocks, *block.Text)
		case messagemedia.BlockImage:
			if deadline {
				continue
			}
			image, ok := extractHarnessImageBlock(block)
			if !ok {
				return nil, nil, "The tool returned an invalid or unsupported image."
			}
			media = append(media, sessioncontract.HarnessToolMedia{
				MediaType: image.MediaType,
				Data:      image.Data,
				SizeBytes: image.SizeBytes,
				Width:     image.Width,
				Height:    image.Height,
			})
		default:
			if deadline {
				continue
			}
			return nil, nil, "The tool returned content that this session cannot read."
		}
	}
	return textBlocks, media, ""
}

func isPureStdoutPreview(preview, stdout string) bool {
	return preview == stdout || (stdout == "" && preview == "(no output)")
}

func appendSandboxSection(base, section string) string {
	if section == "" {
		return base
	}
	if base == "" {
		return section
	}
	if strings.HasSuffix(base, "\n\n") {
		return base + section
	}
	if strings.HasSuffix(base, "\n") {
		return base + "\n" + section
	}
	return base + "\n\n" + section
}

func appendSandboxFooterLine(base, line string) string {
	if line == "" {
		return base
	}
	if base == "" {
		return line
	}
	return base + "\n" + line
}

func filterSandboxBashSummaryBlocks(blocks []harnessRawContentBlock, structured json.RawMessage) ([]harnessRawContentBlock, bool) {
	if len(blocks) < 2 {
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
	var projected projectedSandboxOutput
	if output, summary, ok := parseSandboxToolRawOutput(call.Result); ok {
		projected = projectSandboxToolOutput(call, output, summary, true)
	}
	text := projected.Body
	if text != "" {
		text = applyHarnessToolOutputLimit(ctx, call.ToolName, call.UUID, sandboxResultText(text), spillStore, sessionExternalID)
	}
	for _, footer := range projected.Footers {
		text = appendSandboxFooterLine(text, sandboxResultText(footer))
	}
	notice := formatSandboxTimeoutNotice(call.ToolName, sandboxCallElapsed(call), sandboxTimeoutLimitSeconds(call))
	return sessioncontract.HarnessToolResult{Text: appendSandboxFooterLine(text, notice), Failed: true}
}

const slowToolWallTimeThreshold = 30 * time.Second

func sandboxExecutionElapsed(call db.SandboxToolCall, summary sandboxBashSummary) time.Duration {
	if summary.DurationMS != nil && *summary.DurationMS > 0 {
		return time.Duration(math.Round(*summary.DurationMS)) * time.Millisecond
	}
	return sandboxCallElapsed(call)
}

func appendSlowToolWallTime(text string, elapsed time.Duration) string {
	if elapsed < slowToolWallTimeThreshold {
		return text
	}
	if strings.Contains(text, "[wall_time:") ||
		strings.Contains(text, "timed out after ") ||
		strings.Contains(text, "expired before completion after ") ||
		strings.Contains(text, "[execution timed out;") {
		return text
	}
	return appendSandboxFooterLine(text, "[wall_time: "+formatElapsedDuration(elapsed)+"]")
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

var sandboxExitCodePrefixes = []string{
	"exit code: ",
	"exit code ",
	"exit_code: ",
	"exit_code=",
	"exited with code ",
	"exited with status ",
	"exit status ",
}

func sandboxTextHasExitCode(text string, code int) bool {
	lower := strings.ToLower(text)
	target := fmt.Sprintf("%d", code)
	for _, prefix := range sandboxExitCodePrefixes {
		needle := prefix + target
		offset := 0
		for {
			idx := strings.Index(lower[offset:], needle)
			if idx < 0 {
				break
			}
			end := offset + idx + len(needle)
			if end == len(lower) || lower[end] < '0' || lower[end] > '9' {
				return true
			}
			offset = end
		}
	}
	return false
}

func collectSandboxBashFooters(summary sandboxBashSummary, existing string, pureStdout bool, deadline bool) []string {
	var footers []string
	var seen []string
	for _, msg := range []string{summary.Error, summary.StdoutError, summary.StderrError} {
		if msg == "" || strings.Contains(existing, msg) || slices.Contains(seen, msg) {
			continue
		}
		seen = append(seen, msg)
		footers = append(footers, "[execution error: "+msg+"]")
	}
	if !deadline && summary.ExitCode != nil && *summary.ExitCode != 0 {
		if pureStdout || !sandboxTextHasExitCode(existing, *summary.ExitCode) {
			footers = append(footers, fmt.Sprintf("[Exit code: %d]", *summary.ExitCode))
		}
	}
	if !deadline && summary.TimedOut != nil && *summary.TimedOut {
		if !strings.Contains(existing, "timed out") && !strings.Contains(existing, "on_timeout") {
			footers = append(footers, `[execution timed out; pass a larger timeout (up to 600s) or on_timeout="background" for long commands]`)
		}
	}
	return footers
}

func matchesSandboxExecutionSummary(block ModelRequestContent, structured json.RawMessage) bool {
	if block.Type != "text" || block.Text == nil {
		return false
	}
	var preview, summary any
	return json.Unmarshal([]byte(*block.Text), &preview) == nil &&
		json.Unmarshal(structured, &summary) == nil && reflect.DeepEqual(preview, summary)
}
