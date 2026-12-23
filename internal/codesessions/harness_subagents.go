package codesessions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/preset"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill/toolskill"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent/toolcontrol"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/subagent/tooldelegation"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/systemprompt"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxtools"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const harnessDistributedProviderName = "distributed-spawn"

type harnessDelegationSink interface {
	PublishHarnessDelegation(context.Context, db.CodeSession, db.HarnessTurnLease, db.HarnessTool, db.HarnessDelegation) error
}

type harnessSubagentInterruptSink interface {
	PublishHarnessSubagentInterrupt(context.Context, db.CodeSession, db.HarnessTurnLease, string) error
}

func isHarnessDelegationTool(name string) bool {
	return name == tooldelegation.DefaultToolName || toolcontrol.IsControlToolName(name, true)
}

func harnessSubagentConfig(code db.CodeSession) (*RuntimeSubagentConfig, error) {
	var metadata struct {
		Config struct {
			Subagents *RuntimeSubagentConfig `json:"subagents"`
		} `json:"config"`
	}
	if len(code.Metadata) > 0 {
		if err := json.Unmarshal(code.Metadata, &metadata); err != nil {
			return nil, err
		}
	}
	return metadata.Config.Subagents, nil
}

type harnessPresetCatalog struct {
	registry *preset.Registry
}

func newHarnessPresetCatalog(config *RuntimeSubagentConfig) (subagent.PresetCatalog, error) {
	if config == nil || len(config.Agents) == 0 {
		return nil, nil
	}
	defs := make([]preset.Definition, 0, len(config.Agents))
	for index, agent := range config.Agents {
		defs = append(defs, preset.Definition{
			ID:           agent.Name,
			Name:         agent.Name,
			Description:  agent.Description,
			Order:        index,
			Model:        agent.Model,
			SystemPrompt: agent.SystemPrompt,
			Opaque:       agent.AgentSnapshot,
		})
	}
	reg, err := preset.NewRegistry(defs...)
	if err != nil {
		return nil, err
	}
	return harnessPresetCatalog{registry: reg}, nil
}

func (c harnessPresetCatalog) ResolvePreset(id string) (subagent.PresetSummary, json.RawMessage, bool) {
	def, ok := c.registry.Get(id)
	if !ok {
		return subagent.PresetSummary{}, nil, false
	}
	return subagent.PresetSummary{
		ID:          def.ID,
		Name:        def.Name,
		Description: def.Description,
	}, def.Opaque, true
}

func (c harnessPresetCatalog) ListPresets() []subagent.PresetSummary {
	defs := c.registry.List()
	out := make([]subagent.PresetSummary, 0, len(defs))
	for _, def := range defs {
		out = append(out, subagent.PresetSummary{
			ID:          def.ID,
			Name:        def.Name,
			Description: def.Description,
		})
	}
	return out
}

type distributedSubagentBackend struct {
	handler *Handler
	code    db.CodeSession
	lease   db.HarnessTurnLease
	tool    db.HarnessTool
}

func (distributedSubagentBackend) Name() string {
	return harnessDistributedProviderName
}

func (distributedSubagentBackend) Capabilities() subagent.Capabilities {
	return subagent.Capabilities{
		AgentPreset: true,
		DepthLimit:  true,
		Interrupt:   true,
	}
}

func (distributedSubagentBackend) InheritsParentContext() bool {
	return false
}

func (distributedSubagentBackend) DeliveryMode() subagent.DeliveryMode {
	return subagent.DeliveryParkedToolResult
}

func (b distributedSubagentBackend) Start(ctx context.Context, req subagent.StartRequest) (subagent.DispatchResult, error) {
	if b.handler == nil {
		return subagent.DispatchResult{}, db.ErrInvalidState
	}
	snapshot := req.PresetOpaque
	if req.Inline {
		description := cmp.Or(req.Description, "Subagent")
		session, found, err := b.handler.getSessionByUUIDCached(ctx, b.code.WorkspaceUUID, b.code.SessionUUID)
		if err != nil {
			return subagent.DispatchResult{}, err
		}
		if !found || session.OrganizationUUID != b.code.OrganizationUUID {
			return subagent.DispatchResult{}, db.ErrNotFound
		}
		snapshot, err = harnessInlineSnapshot(session.AgentSnapshot, description)
		if err != nil {
			return subagent.DispatchResult{}, err
		}
	}
	sink, ok := b.handler.service.sink.(harnessDelegationSink)
	if !ok {
		return subagent.DispatchResult{}, db.ErrInvalidState
	}
	err := sink.PublishHarnessDelegation(ctx, b.code, b.lease, b.tool, db.HarnessDelegation{
		AgentSnapshot: snapshot,
		Prompt:        req.Prompt,
	})
	if errors.Is(err, db.ErrSubagentCapacityReached) {
		return subagent.DispatchResult{}, subagent.Errorf(subagent.ErrCodeCapacityReached, "A session can have at most %d non-archived child threads; archive an idle thread through the session API first.", sessioncontract.HarnessMaxSubagentThreads)
	}
	if errors.Is(err, db.ErrHarnessTurnQueueFull) {
		return subagent.DispatchResult{}, subagentTurnQueueFullError()
	}
	if err != nil {
		return subagent.DispatchResult{}, err
	}
	return subagent.ParkedResult(""), nil
}

func (b distributedSubagentBackend) SendMessage(ctx context.Context, req subagent.SendRequest) (subagent.DispatchResult, error) {
	if b.handler == nil {
		return subagent.DispatchResult{}, db.ErrInvalidState
	}
	sink, ok := b.handler.service.sink.(harnessDelegationSink)
	if !ok {
		return subagent.DispatchResult{}, db.ErrInvalidState
	}
	err := sink.PublishHarnessDelegation(ctx, b.code, b.lease, b.tool, db.HarnessDelegation{
		ThreadID: req.TargetAgentID,
		Prompt:   req.Message,
	})
	if errors.Is(err, db.ErrNotFound) {
		return subagent.DispatchResult{}, subagent.NewError(subagent.ErrCodeUnknownAgent, "Unknown subagent thread.")
	}
	if errors.Is(err, db.ErrSessionInputConflict) {
		return subagent.DispatchResult{}, subagent.NewError(subagent.ErrCodeAgentUnavailable, "The subagent thread is running or archived.")
	}
	if errors.Is(err, db.ErrHarnessTurnQueueFull) {
		return subagent.DispatchResult{}, subagentTurnQueueFullError()
	}
	if err != nil {
		return subagent.DispatchResult{}, err
	}
	return subagent.ParkedResult(harness.ThreadID(req.TargetAgentID)), nil
}

func (b distributedSubagentBackend) ListAgents(ctx context.Context, _ subagent.ListRequest) (subagent.ListResult, error) {
	if b.handler == nil {
		return subagent.ListResult{}, db.ErrInvalidState
	}
	threads, err := b.handler.db.ListSessionThreads(ctx, b.code.WorkspaceUUID, b.code.SessionExternalID)
	if err != nil {
		return subagent.ListResult{}, err
	}
	agents := make([]subagent.AgentSummary, 0)
	for _, thread := range threads {
		if thread.ParentThreadUUID == nil || thread.ArchivedAt != nil || thread.Status == "terminated" {
			continue
		}
		var agent struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(thread.AgentSnapshot, &agent); err != nil {
			return subagent.ListResult{}, err
		}
		agents = append(agents, subagent.AgentSummary{
			Agent:  thread.ExternalID,
			Name:   agent.Name,
			Status: thread.Status,
		})
	}
	return subagent.ListResult{
		Active: len(agents),
		Limit:  sessioncontract.HarnessMaxSubagentThreads,
		Agents: agents,
	}, nil
}

func subagentTurnQueueFullError() error {
	return subagent.Errorf(subagent.ErrCodeCapacityReached, "A session can have at most %d queued turns across all threads; wait for active turns to finish before delegating more work.", sessioncontract.HarnessMaxQueuedTurnsPerSession)
}

func (b distributedSubagentBackend) Interrupt(ctx context.Context, req subagent.InterruptRequest) error {
	if b.handler == nil {
		return db.ErrInvalidState
	}
	sink, ok := b.handler.service.sink.(harnessSubagentInterruptSink)
	if !ok {
		return db.ErrInvalidState
	}
	err := sink.PublishHarnessSubagentInterrupt(ctx, b.code, b.lease, req.TargetAgentID)
	if errors.Is(err, db.ErrNotFound) {
		return subagent.NewError(subagent.ErrCodeUnknownAgent, "Unknown subagent thread.")
	}
	if errors.Is(err, db.ErrSessionInputConflict) {
		return subagent.NewError(subagent.ErrCodeAgentUnavailable, "The subagent thread is archived or terminated.")
	}
	return err
}

func harnessSubagentPluginConfigs(config *RuntimeSubagentConfig, backend distributedSubagentBackend) (tooldelegation.Config, toolcontrol.Config, error) {
	registry, err := subagent.NewRegistry(backend)
	if err != nil {
		return tooldelegation.Config{}, toolcontrol.Config{}, err
	}
	catalog, err := newHarnessPresetCatalog(config)
	if err != nil {
		return tooldelegation.Config{}, toolcontrol.Config{}, err
	}
	maxDepth := tooldelegation.DefaultMaxDepth
	delCfg := tooldelegation.Config{
		ProviderName:        harnessDistributedProviderName,
		Registry:            registry,
		Presets:             catalog,
		AllowInline:         config != nil && config.InlineAgents,
		IncludeInterrupt:    true,
		MaxChildThreads:     sessioncontract.HarnessMaxSubagentThreads,
		MaxDepth:            &maxDepth,
		MaxPromptBytes:      sessioncontract.HarnessInputMaxBytes,
		MaxDescriptionBytes: subagent.DefaultMaxDescBytes,
		GuidanceOrder:       systemprompt.OrderToolGuidance,
		ContextOrder:        systemprompt.ContextOrderSubagentDelegation,
	}
	ctrlCfg := toolcontrol.Config{
		Controller:      backend,
		DeliveryMode:    subagent.DeliveryParkedToolResult,
		EnableInterrupt: true,
		MaxPromptBytes:  sessioncontract.HarnessInputMaxBytes,
		MaxResultBytes:  sessioncontract.HarnessToolResultMaxBytes,
		ContextOrder:    systemprompt.ContextOrderSubagentDelegation,
	}
	return delCfg, ctrlCfg, nil
}

func HarnessSubagentToolDefinitions(config *RuntimeSubagentConfig) ([]harness.ToolDefinition, error) {
	if config == nil {
		return nil, nil
	}
	delCfg, ctrlCfg, err := harnessSubagentPluginConfigs(config, distributedSubagentBackend{})
	if err != nil {
		return nil, err
	}
	delTool, err := tooldelegation.BuildToolDefinition(delCfg)
	if err != nil {
		return nil, err
	}
	ctrlTools, err := toolcontrol.BuildToolDefinitions(ctrlCfg)
	if err != nil {
		return nil, err
	}
	defs := make([]harness.ToolDefinition, 0, 1+len(ctrlTools))
	defs = append(defs, delTool)
	defs = append(defs, ctrlTools...)
	return defs, nil
}

func HarnessExecutionToolDefinitions(session db.Session, claim db.HarnessTurnClaim) ([]harness.ToolDefinition, error) {
	if claim.Subagent != nil {
		tools, err := harnessSandboxToolsForSnapshot(claim.Subagent.AgentSnapshot, true)
		if err != nil {
			return nil, err
		}
		webTools, err := harnessWebToolsForSnapshot(claim.Subagent.AgentSnapshot, true)
		if err != nil {
			return nil, err
		}
		tools = append(tools, webTools...)
		defs := sandboxDefinitionsToHarness(tools)
		hasSkills, err := AgentSnapshotHasSkills(claim.Subagent.AgentSnapshot)
		if err != nil {
			return nil, err
		}
		if hasSkills {
			skillDef, err := toolskill.BuildToolDefinition(toolskill.Config{})
			if err != nil {
				return nil, err
			}
			defs = append(defs, skillDef)
		}
		return defs, nil
	}
	tools, err := HarnessModelTools(session)
	if err != nil {
		return nil, err
	}
	defs := sandboxDefinitionsToHarness(tools)
	hasSkills, err := AgentSnapshotHasSkills(session.AgentSnapshot)
	if err != nil {
		return nil, err
	}
	if hasSkills {
		skillDef, err := toolskill.BuildToolDefinition(toolskill.Config{})
		if err != nil {
			return nil, err
		}
		defs = append(defs, skillDef)
	}
	config, err := harnessSubagentConfig(claim.CodeSession)
	if err != nil || config == nil {
		return defs, err
	}
	subDefs, err := HarnessSubagentToolDefinitions(config)
	if err != nil {
		return nil, err
	}
	return append(defs, subDefs...), nil
}

func HarnessExecutionTools(session db.Session, claim db.HarnessTurnClaim) ([]sandboxtools.Definition, error) {
	defs, err := HarnessExecutionToolDefinitions(session, claim)
	if err != nil {
		return nil, err
	}
	out := make([]sandboxtools.Definition, 0, len(defs))
	for _, def := range defs {
		out = append(out, sandboxtools.Definition{
			Name:        def.Name,
			Description: def.Description,
			InputSchema: def.InputSchema,
		})
	}
	return out, nil
}

func sandboxDefinitionsToHarness(tools []sandboxtools.Definition) []harness.ToolDefinition {
	defs := make([]harness.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		pool := harness.ToolPoolSandbox
		if tool.Name == sessioncontract.HarnessAskUserQuestion {
			pool = harness.ToolPoolBuiltin
		} else if isWebToolName(tool.Name) {
			pool = harness.ToolPoolHost
		}
		defs = append(defs, harness.ToolDefinition{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.InputSchema,
			Pool:        pool,
		})
	}
	return defs
}

func (h *Handler) harnessDelegationOutcome(ctx context.Context, code db.CodeSession, lease db.HarnessTurnLease, tool db.HarnessTool) (sessioncontract.HarnessToolResult, bool, error) {
	config, err := harnessSubagentConfig(code)
	if err != nil {
		return sessioncontract.HarnessToolResult{}, false, err
	}
	if config == nil || lease.Ref.EffectiveThreadUUID() != lease.Ref.SessionUUID {
		return failedHarnessDelegation("Subagent delegation is disabled for this thread."), false, nil
	}
	backend := distributedSubagentBackend{
		handler: h,
		code:    code,
		lease:   lease,
		tool:    tool,
	}
	delCfg, ctrlCfg, err := harnessSubagentPluginConfigs(config, backend)
	if err != nil {
		return sessioncontract.HarnessToolResult{}, false, err
	}
	threadID := harness.ThreadID(lease.Ref.EffectiveThreadUUID())
	callID := harness.ToolCallID(tool.CallID)
	var dispatched subagent.DispatchResult
	if tool.Name == tooldelegation.DefaultToolName {
		dispatched, err = tooldelegation.Dispatch(ctx, delCfg, callID, tool.Arguments, tooldelegation.Scope{
			ThreadID: threadID,
		})
	} else {
		dispatched, err = toolcontrol.Dispatch(ctx, ctrlCfg, tool.Name, callID, tool.Arguments, toolcontrol.Scope{
			ThreadID: threadID,
		})
	}
	if err != nil {
		return sessioncontract.HarnessToolResult{}, false, err
	}
	if dispatched.Kind == subagent.DispatchParked {
		return sessioncontract.HarnessToolResult{}, true, nil
	}
	return sessioncontract.HarnessToolResult{
		Text:   dispatched.ToolResult.Text,
		Failed: dispatched.ToolResult.Failed,
	}, false, nil
}

func harnessInlineSnapshot(parent json.RawMessage, name string) (json.RawMessage, error) {
	var snapshot struct {
		Type       string          `json:"type"`
		Name       string          `json:"name"`
		Model      json.RawMessage `json:"model"`
		Tools      json.RawMessage `json:"tools"`
		MCPServers json.RawMessage `json:"mcp_servers"`
		Skills     json.RawMessage `json:"skills,omitempty"`
		System     string          `json:"system"`
	}
	if err := json.Unmarshal(parent, &snapshot); err != nil {
		return nil, err
	}
	if len(snapshot.Model) > 0 {
		snapshot.Model = stripModelEffort(snapshot.Model)
	}
	if len(snapshot.MCPServers) == 0 {
		snapshot.MCPServers = json.RawMessage(`[]`)
	}
	snapshot.Type, snapshot.Name, snapshot.System = "inline", name, ""
	return json.Marshal(snapshot)
}

func stripModelEffort(raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	if _, hasEffort := fields["effort"]; !hasEffort {
		return raw
	}
	delete(fields, "effort")
	encoded, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return encoded
}

func failedHarnessDelegation(text string) sessioncontract.HarnessToolResult {
	return sessioncontract.HarnessToolResult{Text: text, Failed: true}
}
