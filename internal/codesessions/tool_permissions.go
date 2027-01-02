package codesessions

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/mcpnames"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
)

type resolvedToolPermission string

const (
	resolvedToolPermissionAllow resolvedToolPermission = "allow"
	resolvedToolPermissionAsk   resolvedToolPermission = "ask"
	resolvedToolPermissionDeny  resolvedToolPermission = "deny"
	resolvedToolPermissionAuto  resolvedToolPermission = "auto"
)

type toolIdentity struct {
	Automatic  bool
	Kind       string
	ServerName string
	ToolName   string
}

type toolPermissionRequest struct {
	RequestedAt     time.Time      `json:"requested_at,omitzero"`
	PublicEventID   string         `json:"public_event_id"`
	EventType       string         `json:"event_type"`
	ToolName        string         `json:"tool_name"`
	RequestID       string         `json:"request_id"`
	ToolUseID       string         `json:"provider_tool_use_id"`
	SessionThreadID string         `json:"session_thread_id,omitempty"`
	Input           map[string]any `json:"input"`
}

func (s *Service) handleToolPermissionRequest(ctx context.Context, codeSessionID string, workerEpoch int64, payload *workerControlRequestPayload, meta EventMetadata) error {
	if s == nil {
		return nil
	}
	if payload.Request.Subtype == "request_oauth" {
		return s.handleOAuthRequest(ctx, codeSessionID, workerEpoch, payload, meta)
	}
	toolName := firstNonEmpty(payload.Request.ToolName, payload.ToolName)
	threadID := workerOutputSessionThreadID(payload)
	if payload.Request.AgentID != "" {
		codeSession, found, err := s.db.GetCodeSession(ctx, codeSessionID)
		if err != nil {
			return err
		}
		if !found {
			return db.ErrNotFound
		}
		threadID, err = s.modelRequestThread(ctx, codeSession, payload.Request.AgentID)
		if err != nil {
			s.logger.ErrorContext(ctx, "resolve subagent permission thread", "code_session_id", codeSessionID, "error", err)
			return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, toolPermissionRequestFromWorkerEvent(payload, meta), resolvedToolPermissionDeny, "unknown-subagent", "Subagent thread could not be resolved.", "", "")
		}
		payload.Request.SessionThreadID = threadID
	}
	permission, identity, err := s.resolveToolPermission(ctx, codeSessionID, toolName, threadID)
	if err != nil {
		s.logger.ErrorContext(ctx, "resolve tool permission", "code_session_id", codeSessionID, "tool_name", toolName, "error", err)
		return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, toolPermissionRequestFromWorkerEvent(payload, meta), resolvedToolPermissionDeny, "invalid-thread", "Tool permission could not be resolved.", "", "")
	}
	if payload.Request.ToolAvailable != nil && !*payload.Request.ToolAvailable {
		permission = resolvedToolPermissionDeny
	}
	s.logger.DebugContext(ctx, "resolved tool permission", "code_session_id", codeSessionID, "tool_name", toolName, "tool_kind", identity.Kind, "server_name", identity.ServerName, "normalized_tool_name", identity.ToolName, "permission", permission)
	if isDeniedCustomTool(identity, permission) {
		observeToolPermissionDecision(ctx, codeSessionID, toolName, permission, identity)
		return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, toolPermissionRequestFromWorkerEvent(payload, meta), permission, "auto-deny", "", "", "")
	}
	request, payloads, err := toolPermissionPublicPayloads(codeSessionID, payload, meta, identity, permission)
	if err != nil {
		return err
	}
	observeToolPermissionDecision(ctx, codeSessionID, toolName, permission, identity)
	if len(payloads) == 0 {
		return nil
	}
	external, err := s.selfHostedCodeSession(ctx, codeSessionID)
	if err != nil {
		return err
	}
	external = external && identity.Kind == "agent_toolset"
	waitForResult := external || request.EventType == "agent.custom_tool_use"
	if permission == resolvedToolPermissionAsk || (waitForResult && permission == resolvedToolPermissionAllow) {
		if err := s.persistToolPermissionRequest(ctx, codeSessionID, workerEpoch, request); err != nil {
			if errors.Is(err, db.ErrInvalidState) {
				return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, request, resolvedToolPermissionDeny, "terminated-thread", "Subagent thread has terminated.", "", "")
			}
			return err
		}
	}
	if waitForResult && permission == resolvedToolPermissionAllow {
		pending, err := toolRequiresActionPayload(codeSessionID, request, time.Now().UTC())
		if err != nil {
			return err
		}
		payloads = append(payloads, pending)
	}
	if err := s.publishWorkerPublicPayloads(ctx, codeSessionID, payloads); err != nil {
		return err
	}
	return s.completeToolPermissionDecision(ctx, codeSessionID, workerEpoch, request, permission, waitForResult)
}

func isDeniedCustomTool(identity toolIdentity, permission resolvedToolPermission) bool {
	return permission == resolvedToolPermissionDeny && identity.Kind == "custom"
}

func (s *Service) completeToolPermissionDecision(ctx context.Context, codeSessionID string, workerEpoch int64, request toolPermissionRequest, permission resolvedToolPermission, waitForResult bool) error {
	switch permission {
	case resolvedToolPermissionAllow:
		if waitForResult {
			return nil
		}
		return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, request, permission, "auto-approve", "", "", "")
	case resolvedToolPermissionDeny:
		return s.respondToToolPermissionRequest(ctx, codeSessionID, workerEpoch, request, permission, "auto-deny", "", "", "")
	default:
		return nil
	}
}

func toolPermissionRequestFromWorkerEvent(payload *workerControlRequestPayload, meta EventMetadata) toolPermissionRequest {
	return toolPermissionRequest{
		ToolName:        firstNonEmpty(payload.Request.ToolName, payload.ToolName),
		RequestID:       firstNonEmpty(requestIDString(meta.RequestID), payload.RequestID),
		ToolUseID:       payload.Request.ToolUseID,
		SessionThreadID: workerOutputSessionThreadID(payload),
		Input:           payload.Request.Input,
	}
}

type toolPermissionDB interface {
	GetCodeSession(ctx context.Context, externalID string) (db.CodeSession, bool, error)
	GetSessionThread(ctx context.Context, workspaceUUID, sessionExternalID, threadExternalID string) (db.SessionThread, error)
	GetSessionCore(ctx context.Context, workspaceUUID, externalID string) (db.Session, bool, error)
}

func (s *Service) permissions() toolPermissionDB {
	if s.permissionDB != nil {
		return s.permissionDB
	}
	return s.db
}

func (s *Service) resolveToolPermission(ctx context.Context, codeSessionID string, claudeToolName string, threadID string) (resolvedToolPermission, toolIdentity, error) {
	if !s.builtinTools().available(claudeToolName) {
		return resolvedToolPermissionDeny, parseClaudeToolIdentity(claudeToolName), nil
	}
	store := s.permissions()
	codeSession, found, err := store.GetCodeSession(ctx, codeSessionID)
	if err != nil {
		return resolvedToolPermissionAsk, parseClaudeToolIdentity(claudeToolName), err
	}
	if !found {
		return resolvedToolPermissionAsk, parseClaudeToolIdentity(claudeToolName), db.ErrNotFound
	}
	if threadID != "" {
		thread, err := store.GetSessionThread(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID, threadID)
		if err != nil {
			return resolvedToolPermissionDeny, parseClaudeToolIdentity(claudeToolName), err
		}
		if thread.Status == "terminated" {
			return resolvedToolPermissionDeny, parseClaudeToolIdentity(claudeToolName), nil
		}
		if isDelegationTool(claudeToolName) && thread.ParentThreadExternalID != nil {
			return resolvedToolPermissionDeny, toolIdentity{Kind: "delegation", ToolName: claudeToolName}, nil
		}
		if thread.ParentThreadExternalID != nil {
			if len(thread.AgentSnapshot) == 0 || string(thread.AgentSnapshot) == "null" {
				return resolvedToolPermissionDeny, parseClaudeToolIdentity(claudeToolName), nil
			}
			permission, identity := resolveToolPermissionFromAgentSnapshot(thread.AgentSnapshot, claudeToolName)
			if identity.Kind == "custom" {
				return resolvedToolPermissionDeny, identity, nil
			}
			return permission, identity, nil
		}
	}
	session, found, err := store.GetSessionCore(ctx, codeSession.WorkspaceUUID, codeSession.SessionExternalID)
	if err != nil {
		return resolvedToolPermissionAsk, parseClaudeToolIdentity(claudeToolName), err
	}
	if !found {
		return resolvedToolPermissionAsk, parseClaudeToolIdentity(claudeToolName), db.ErrNotFound
	}
	permission, identity := resolveToolPermissionFromAgentSnapshot(session.AgentSnapshot, claudeToolName)
	return permission, identity, nil
}

type toolPermissionToolset struct {
	Type          string               `json:"type"`
	Name          string               `json:"name"`
	Description   string               `json:"description"`
	InputSchema   json.RawMessage      `json:"input_schema"`
	ServerName    string               `json:"mcp_server_name"`
	Configs       []mcpToolDeclaration `json:"configs"`
	DefaultConfig mcpToolDeclaration   `json:"default_config"`
}

type toolPermissionSnapshot struct {
	MCPServers []mcpServerDeclaration  `json:"mcp_servers"`
	Tools      []toolPermissionToolset `json:"tools"`
	Multiagent json.RawMessage         `json:"multiagent"`
}

func resolveToolPermissionFromAgentSnapshot(agentSnapshot json.RawMessage, claudeToolName string) (resolvedToolPermission, toolIdentity) {
	identity := parseClaudeToolIdentity(claudeToolName)
	var snapshot toolPermissionSnapshot
	if err := json.Unmarshal(agentSnapshot, &snapshot); err != nil {
		return resolvedToolPermissionAsk, identity
	}
	switch {
	case isDelegationTool(claudeToolName):
		return delegationToolPermission(snapshot.Multiagent), toolIdentity{Kind: "delegation", ToolName: claudeToolName}
	case strings.HasPrefix(claudeToolName, "mcp__"):
		canonical, found := resolveMCPToolIdentity(snapshot, claudeToolName)
		if !found {
			return resolvedToolPermissionAsk, identity
		}
		return resolvedToolPermissionEvaluation(resolveMCPToolPermission(snapshot.Tools, canonical.ServerName, canonical.ToolName), canonical)
	case identity.Kind == "agent_toolset":
		return resolvedToolPermissionEvaluation(resolveAgentToolPermission(snapshot.Tools, identity.ToolName), identity)
	default:
		if hasConfiguredCustomTool(snapshot.Tools, claudeToolName) {
			return resolvedToolPermissionAllow, toolIdentity{Kind: "custom", ToolName: claudeToolName}
		}
		return resolvedToolPermissionDeny, identity
	}
}

// Claude Code replaces dots in API-valid server names with underscores. Match
// complete declared server prefixes, since consecutive dots can become "__".
// An exact spelling must not override another server with the same wire name.
func resolveMCPToolIdentity(snapshot toolPermissionSnapshot, claudeToolName string) (toolIdentity, bool) {
	serverNames := make(map[string]struct{}, len(snapshot.MCPServers))
	for _, server := range snapshot.MCPServers {
		serverNames[server.Name] = struct{}{}
	}
	// Older snapshots can contain toolsets without a separate server list.
	for _, toolset := range snapshot.Tools {
		if toolset.Type == "mcp_toolset" {
			serverNames[toolset.ServerName] = struct{}{}
		}
	}
	var identity toolIdentity
	for serverName := range serverNames {
		if serverName == "" {
			continue
		}
		toolName, found := strings.CutPrefix(claudeToolName, "mcp__"+serverName+"__")
		if !found {
			runtimeName := mcpnames.ToolPrefix(serverName)
			toolName, found = strings.CutPrefix(claudeToolName, "mcp__"+runtimeName+"__")
		}
		if !found || toolName == "" {
			continue
		}
		if identity.ServerName != "" {
			return toolIdentity{}, false
		}
		identity = toolIdentity{Kind: "mcp", ServerName: serverName, ToolName: toolName}
	}
	return identity, identity.ServerName != ""
}

func parseClaudeToolIdentity(toolName string) toolIdentity {
	toolName = strings.TrimSpace(toolName)
	if after, ok := strings.CutPrefix(toolName, "mcp__"); ok {
		server, tool, found := strings.Cut(after, "__")
		if found && strings.TrimSpace(server) != "" && strings.TrimSpace(tool) != "" {
			return toolIdentity{Kind: "mcp", ServerName: strings.TrimSpace(server), ToolName: strings.TrimSpace(tool)}
		}
	}
	if managedName := managedAgentToolName(toolName); managedName != "" {
		return toolIdentity{Kind: "agent_toolset", ToolName: managedName}
	}
	return toolIdentity{Kind: "unknown", ToolName: toolName}
}

func managedAgentToolName(claudeToolName string) string {
	switch strings.ToLower(strings.TrimSpace(claudeToolName)) {
	case "askuserquestion", "ask_user_question":
		return "ask_user_question"
	case "bash":
		return "bash"
	case "edit", "multiedit":
		return "edit"
	case "read":
		return "read"
	case "write":
		return "write"
	case "glob":
		return "glob"
	case "grep":
		return "grep"
	case "webfetch", "web_fetch":
		return "web_fetch"
	case "websearch", "web_search":
		return "web_search"
	case sessionports.ToolName:
		return sessionports.ToolName
	default:
		return ""
	}
}

func resolvedToolPermissionEvaluation(permission resolvedToolPermission, identity toolIdentity) (resolvedToolPermission, toolIdentity) {
	if permission == resolvedToolPermissionAuto {
		identity.Automatic = true
		return resolvedToolPermissionAsk, identity
	}
	return permission, identity
}

func resolveMCPToolPermission(tools []toolPermissionToolset, serverName string, toolName string) resolvedToolPermission {
	for _, toolset := range tools {
		if toolset.Type != "mcp_toolset" || toolset.ServerName != serverName {
			continue
		}
		if config, ok := findToolConfig(toolset.Configs, toolName); ok {
			return permissionFromToolConfig(config, "always_ask")
		}
		return permissionFromToolConfig(toolset.DefaultConfig, "always_ask")
	}
	return resolvedToolPermissionAsk
}

func resolveAgentToolPermission(tools []toolPermissionToolset, toolName string) resolvedToolPermission {
	for _, toolset := range tools {
		if toolset.Type != "agent_toolset_20260401" {
			continue
		}
		if config, ok := findToolConfig(toolset.Configs, toolName); ok {
			return permissionFromToolConfig(config, "always_allow")
		}
		if explicitOnlyAgentTool(toolName) {
			return resolvedToolPermissionDeny
		}
		return permissionFromToolConfig(toolset.DefaultConfig, "always_allow")
	}
	if explicitOnlyAgentTool(toolName) {
		return resolvedToolPermissionDeny
	}
	return resolvedToolPermissionAllow
}

func explicitOnlyAgentTool(toolName string) bool {
	return toolName == "ask_user_question"
}

func permissionFromToolConfig(config mcpToolDeclaration, fallbackPolicy string) resolvedToolPermission {
	if config.Enabled != nil && !*config.Enabled {
		return resolvedToolPermissionDeny
	}
	policy := config.PermissionPolicy.Type
	if policy == "" {
		policy = fallbackPolicy
	}
	switch policy {
	case "always_allow", "allow":
		return resolvedToolPermissionAllow
	case "always_ask", "ask":
		return resolvedToolPermissionAsk
	case "auto":
		return resolvedToolPermissionAuto
	default:
		return resolvedToolPermissionAsk
	}
}

func findToolConfig(configs []mcpToolDeclaration, toolName string) (mcpToolDeclaration, bool) {
	for _, config := range configs {
		if config.Name == toolName {
			return config, true
		}
	}
	return mcpToolDeclaration{}, false
}

func objectField(object map[string]any, field string) map[string]any {
	if object == nil {
		return map[string]any{}
	}
	nested, _ := object[field].(map[string]any)
	if nested == nil {
		return map[string]any{}
	}
	return nested
}

func toolPermissionSessionThreadID(object map[string]any) string {
	request := objectField(object, "request")
	data := objectField(object, "data")
	metadata := objectField(object, "metadata")
	return firstNonEmpty(
		stringField(object, "session_thread_id"),
		stringField(object, "thread_id"),
		stringField(request, "session_thread_id"),
		stringField(request, "thread_id"),
		stringField(data, "session_thread_id"),
		stringField(data, "thread_id"),
		stringField(metadata, "session_thread_id"),
		stringField(metadata, "thread_id"),
	)
}

func workerOutputSessionThreadID(payload *workerControlRequestPayload) string {
	return firstNonEmpty(
		payload.SessionThreadID,
		payload.ThreadID,
		payload.Request.SessionThreadID,
		payload.Request.ThreadID,
		payload.Data.SessionThreadID,
		payload.Data.ThreadID,
		payload.Metadata.SessionThreadID,
		payload.Metadata.ThreadID,
	)
}

func (s *Service) queueControlResponseForToolConfirmation(ctx context.Context, codeSession db.CodeSession, event db.SessionEvent) (bool, error) {
	payload := rawObject(event.Payload)
	toolUseID := stringField(payload, "tool_use_id")
	if toolUseID == "" {
		return false, nil
	}
	request, err := toolPermissionRequestFromMetadata(codeSession.WorkerExternalMetadata, codeSession.ExternalID, toolUseID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			settled, settledErr := s.hasSettledToolControlInput(ctx, codeSession, event.ExternalID, toolUseID, toolPermissionSessionThreadID(payload))
			if settledErr != nil {
				return false, settledErr
			}
			if settled {
				return true, nil
			}
			return false, db.ErrSessionToolUseNotPending
		}
		return false, err
	}
	if request.EventType == "agent.custom_tool_use" {
		return false, nil
	}
	var behavior resolvedToolPermission
	switch stringField(payload, "result") {
	case "allow":
		behavior = resolvedToolPermissionAllow
	case "deny":
		behavior = resolvedToolPermissionDeny
	default:
		return false, nil
	}
	external, err := s.selfHostedCodeSession(ctx, codeSession.ExternalID)
	if err != nil {
		return false, err
	}
	if external && behavior == resolvedToolPermissionAllow {
		ack, err := marshalRaw(map[string]any{"type": "keep_alive", "id": event.ExternalID, "uuid": event.ExternalID})
		if err != nil {
			return false, err
		}
		return true, s.publishControlResponse(ctx, codeSession.ExternalID, codeSession.CurrentWorkerEpoch, ack, "self-hosted-tool-confirmation", "external-confirmation:"+event.ExternalID, "", false, nil, "")
	}
	denyMessage := stringField(payload, "deny_message")
	sessionThreadID := firstNonEmpty(toolPermissionSessionThreadID(payload), request.SessionThreadID)
	if err := s.respondToToolPermissionRequest(ctx, codeSession.ExternalID, codeSession.CurrentWorkerEpoch, request, behavior, "tool-confirmation", denyMessage, sessionThreadID, event.ExternalID); err != nil {
		return false, err
	}
	return true, nil
}

const legacyToolPermissionRequestMetadataKey = maevents.ToolPermissionRequestMetadataKey

func toolPermissionRequestMetadataKey(publicEventID string) string {
	return legacyToolPermissionRequestMetadataKey + ":" + publicEventID
}

func (s *Service) persistToolPermissionRequest(ctx context.Context, codeSessionID string, workerEpoch int64, request toolPermissionRequest) error {
	if workerEpoch <= 0 {
		codeSession, found, err := s.db.GetCodeSession(ctx, codeSessionID)
		if err != nil {
			return err
		}
		if !found {
			return db.ErrNotFound
		}
		workerEpoch = codeSession.CurrentWorkerEpoch
	}
	request.RequestedAt = time.Now().UTC()
	metadata, err := marshalRaw(map[string]any{toolPermissionRequestMetadataKey(request.PublicEventID): request})
	if err != nil {
		return err
	}
	_, err = s.db.UpdateCodeSessionWorkerState(ctx, codeSessionID, db.UpdateCodeSessionWorkerStateInput{
		WorkerEpoch:         workerEpoch,
		ExternalMetadataSet: true,
		ExternalMetadata:    metadata,
		RequiredThreadID:    request.SessionThreadID,
	})
	return err
}

func toolPermissionRequestFromMetadata(raw json.RawMessage, codeSessionID, publicEventID string) (toolPermissionRequest, error) {
	resolvedID, err := maevents.ResolvePendingToolEventID(raw, codeSessionID, "", "", publicEventID)
	if err != nil {
		return toolPermissionRequest{}, err
	}
	if resolvedID == "" {
		return toolPermissionRequest{}, db.ErrNotFound
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return toolPermissionRequest{}, err
	}
	requestRaw := metadata[toolPermissionRequestMetadataKey(resolvedID)]
	if len(requestRaw) == 0 {
		requestRaw = metadata[legacyToolPermissionRequestMetadataKey]
	}
	var request toolPermissionRequest
	if len(requestRaw) == 0 {
		return toolPermissionRequest{}, db.ErrNotFound
	}
	if err := json.Unmarshal(requestRaw, &request); err != nil {
		return toolPermissionRequest{}, err
	}
	if request.PublicEventID != resolvedID || request.RequestID == "" || request.ToolUseID == "" {
		return toolPermissionRequest{}, db.ErrNotFound
	}
	return request, nil
}

type userCustomToolResultPayload struct {
	CustomToolUseID string                  `json:"custom_tool_use_id"`
	Content         []selfHostedToolContent `json:"content"`
	IsError         bool                    `json:"is_error"`
	SessionThreadID string                  `json:"session_thread_id"`
}

func (s *Service) queueControlResponseForCustomToolResult(ctx context.Context, codeSession db.CodeSession, event db.SessionEvent) (bool, error) {
	var payload userCustomToolResultPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return false, err
	}
	request, err := toolPermissionRequestFromMetadata(codeSession.WorkerExternalMetadata, codeSession.ExternalID, payload.CustomToolUseID)
	if errors.Is(err, db.ErrNotFound) {
		settled, settledErr := s.hasSettledToolControlInput(ctx, codeSession, event.ExternalID, payload.CustomToolUseID, payload.SessionThreadID)
		if settledErr != nil {
			return false, settledErr
		}
		if settled {
			return true, nil
		}
		return false, db.ErrSessionInputConflict
	}
	if err != nil {
		return false, err
	}
	if request.EventType != "agent.custom_tool_use" {
		return false, nil
	}
	if request.ToolName == "RequestOAuth" {
		if err := s.sink.ProcessCodeSessionInputs(ctx, codeSession, codeSession.CurrentWorkerEpoch, []string{event.ExternalID}); err != nil {
			return true, err
		}
	}
	if sandboxOAuthRequest(request) {
		return true, s.publishInboundHandoff(ctx, codeSession, db.CodeSessionHandoffOptions{CompletedToolID: request.PublicEventID, WakeWithoutInterrupts: true}, true, func(db.CodeSession, map[string]bool) error { return nil })
	}
	content := normalizeCustomToolResultContent(request.ToolName, payload.Content, payload.IsError)
	return true, s.sendToolDecision(ctx, codeSession.ExternalID, codeSession.CurrentWorkerEpoch, request, map[string]any{
		"behavior":       "allow",
		"externalResult": map[string]any{"content": content, "isError": payload.IsError},
	}, "custom-tool-result", firstNonEmpty(payload.SessionThreadID, request.SessionThreadID), event.ExternalID)
}

func normalizeCustomToolResultContent(toolName string, content []selfHostedToolContent, isError bool) []selfHostedToolContent {
	if isError && len(content) == 0 {
		if managedAgentToolName(toolName) == "ask_user_question" {
			return []selfHostedToolContent{{Type: "text", Text: "User declined to answer."}}
		}
		return []selfHostedToolContent{{Type: "text", Text: "Custom tool execution failed."}}
	}
	if content == nil {
		return []selfHostedToolContent{}
	}
	return content
}

func cloneStringAnyMap(value map[string]any) map[string]any {
	cloned := maps.Clone(value)
	if cloned == nil {
		return map[string]any{}
	}
	return cloned
}

func (s *Service) respondToToolPermissionRequest(ctx context.Context, codeSessionID string, workerEpoch int64, request toolPermissionRequest, behavior resolvedToolPermission, source string, denyMessage string, sessionThreadID string, inputEventID string) error {
	if request.RequestID == "" {
		return nil
	}
	observeToolPermissionResponse(ctx, codeSessionID, behavior, source, request.RequestedAt)
	if request.Input == nil {
		request.Input = map[string]any{}
	}
	response := map[string]any{
		"behavior":     string(behavior),
		"updatedInput": request.Input,
	}
	if request.ToolUseID != "" {
		response["toolUseID"] = request.ToolUseID
	}
	sessionThreadID = firstNonEmpty(sessionThreadID, request.SessionThreadID)
	if sessionThreadID != "" {
		response["sessionThreadID"] = sessionThreadID
		response["session_thread_id"] = sessionThreadID
	}
	if behavior == resolvedToolPermissionDeny {
		if strings.TrimSpace(denyMessage) == "" {
			denyMessage = "Tool is denied by the agent permission policy."
		}
		response["message"] = denyMessage
		response["denyMessage"] = denyMessage
	}
	return s.sendToolDecision(ctx, codeSessionID, workerEpoch, request, response, source, sessionThreadID, inputEventID)
}

func (s *Service) sendToolDecision(ctx context.Context, codeSessionID string, workerEpoch int64, request toolPermissionRequest, response map[string]any, source, sessionThreadID, inputEventID string) error {
	now := time.Now().UTC()
	payloadObject := map[string]any{
		"type":       "control_response",
		"uuid":       controlResponseUUID(codeSessionID, request.RequestID),
		"session_id": codeSessionID,
		"created_at": formatTime(now),
		"timestamp":  formatTime(now),
		"response": map[string]any{
			"subtype":    "success",
			"request_id": request.RequestID,
			"response":   response,
		},
	}
	if inputEventID != "" {
		payloadObject["id"] = inputEventID
	}
	if sessionThreadID != "" {
		payloadObject["session_thread_id"] = sessionThreadID
	}
	payload, err := marshalRaw(payloadObject)
	if err != nil {
		return err
	}
	completedToolID := ""
	var expectedRequest *toolPermissionRequest
	if inputEventID != "" {
		completedToolID = request.PublicEventID
		expectedRequest = &request
	}
	wake := inputEventID != "" || request.ToolName == "RequestOAuth"
	if s.controlResponseWriter != nil {
		return s.controlResponseWriter(ctx, codeSessionID, workerEpoch, payload, source, "control-response:"+request.RequestID, completedToolID, wake, expectedRequest, inputEventID)
	}
	return s.publishControlResponse(ctx, codeSessionID, workerEpoch, payload, source, "control-response:"+request.RequestID, completedToolID, wake, expectedRequest, inputEventID)
}

// controlResponseUUID preserves the UUIDv5 output previously produced with the
// OID namespace. SHA-1 is required by UUIDv5 and is not used for security here.
func controlResponseUUID(codeSessionID, requestID string) string {
	namespace := uuid.UUID{0x6b, 0xa7, 0xb8, 0x12, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	name := codeSessionID + "\x00control_response\x00" + requestID
	payload := make([]byte, 0, len(namespace)+len(name))
	payload = append(payload, namespace[:]...)
	payload = append(payload, name...)
	digest := sha1.Sum(payload)

	var result uuid.UUID
	copy(result[:], digest[:])
	result[6] = (result[6] & 0x0f) | 0x50
	result[8] = (result[8] & 0x3f) | 0x80
	return result.String()
}

func toolPermissionPublicPayloads(codeSessionID string, payload *workerControlRequestPayload, meta EventMetadata, identity toolIdentity, permission resolvedToolPermission) (toolPermissionRequest, []json.RawMessage, error) {
	request := toolPermissionRequestFromWorkerEvent(payload, meta)
	if request.ToolName == "" || request.ToolUseID == "" || request.RequestID == "" {
		return request, nil, nil
	}
	now := time.Now().UTC()
	request, toolRaw, err := toolCallPublicPayload(codeSessionID, request, identity, permission, now)
	if err != nil {
		return toolPermissionRequest{}, nil, err
	}
	payloads := []json.RawMessage{toolRaw}
	if permission != resolvedToolPermissionAsk {
		return request, payloads, nil
	}
	statusRaw, err := toolRequiresActionPayload(codeSessionID, request, now)
	if err != nil {
		return toolPermissionRequest{}, nil, err
	}
	return request, append(payloads, statusRaw), nil
}

func toolRequiresActionPayload(codeSessionID string, request toolPermissionRequest, at time.Time) (json.RawMessage, error) {
	return marshalRaw(map[string]any{
		"id":                stablePublicEventID(codeSessionID, request.RequestID+"\x00tool_permission_requires_action"),
		"type":              "session.thread_status_idle",
		"session_thread_id": request.SessionThreadID,
		"stop_reason": map[string]any{
			"event_ids": []string{request.PublicEventID},
			"type":      "requires_action",
		},
		"processed_at": formatTime(at),
	})
}

func toolCallPublicPayload(codeSessionID string, request toolPermissionRequest, identity toolIdentity, permission resolvedToolPermission, at time.Time) (toolPermissionRequest, json.RawMessage, error) {
	eventType, publicName := toolPermissionPublicIdentity(request.ToolName, identity)
	toolEventID := maevents.ToolUseEventID(codeSessionID, request.ToolUseID, request.SessionThreadID)
	request.PublicEventID = toolEventID
	request.EventType = eventType
	if request.SessionThreadID != "" {
		request.PublicEventID = derivedPrimarySessionEventID(codeSessionID, toolEventID, eventType)
	}
	toolPayload := map[string]any{
		"id":           toolEventID,
		"type":         eventType,
		"name":         publicName,
		"input":        cloneStringAnyMap(request.Input),
		"processed_at": formatTime(at),
	}
	if eventType != "agent.custom_tool_use" {
		toolPayload["evaluated_permission"] = string(permission)
		if permission == resolvedToolPermissionAllow {
			toolPayload["evaluation"] = map[string]string{"type": "always_allow"}
		}
		if !identity.Automatic && permission == resolvedToolPermissionAsk {
			toolPayload["evaluation"] = map[string]string{"type": "always_ask"}
		}
		if identity.Automatic && permission == resolvedToolPermissionAsk {
			toolPayload["evaluation"] = map[string]any{"type": "auto", "evaluated_permission": map[string]string{"type": "ask", "reason_code": "indeterminate"}}
		}
	}
	if eventType == "agent.mcp_tool_use" {
		toolPayload["mcp_server_name"] = identity.ServerName
	}
	if request.SessionThreadID != "" {
		toolPayload["session_thread_id"] = request.SessionThreadID
	}
	toolRaw, err := marshalRaw(toolPayload)
	return request, toolRaw, err
}

func toolPermissionPublicIdentity(toolName string, identity toolIdentity) (string, string) {
	if identity.Kind == "oauth" {
		return "agent.custom_tool_use", "RequestOAuth"
	}
	if identity.Kind == "agent_toolset" && identity.ToolName == "ask_user_question" {
		return "agent.custom_tool_use", "AskUserQuestion"
	}
	if identity.Kind == "custom" {
		return "agent.custom_tool_use", identity.ToolName
	}
	if identity.Kind == "mcp" {
		return "agent.mcp_tool_use", identity.ToolName
	}
	if identity.Kind == "agent_toolset" {
		return "agent.tool_use", identity.ToolName
	}
	return "agent.tool_use", toolName
}
