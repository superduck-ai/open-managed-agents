package codesessions

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/superduck-ai/open-managed-agents/internal/agents"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
)

var sandboxToolNames = []string{"Bash", "Read", "Write", "Edit", "Grep", "Glob", "web_search", "web_fetch", "ask_user_question", sessionports.ToolName}

type builtinToolCatalog struct {
	portURL bool
}

func builtinToolCatalogFor(settings *sessionports.Settings) builtinToolCatalog {
	return builtinToolCatalog{portURL: settings.Enabled()}
}

func (c builtinToolCatalog) names() []string {
	if c.portURL {
		return sandboxToolNames
	}
	return slices.DeleteFunc(slices.Clone(sandboxToolNames), func(name string) bool {
		return name == sessionports.ToolName
	})
}

func (c builtinToolCatalog) available(claudeToolName string) bool {
	return c.portURL || managedAgentToolName(claudeToolName) != sessionports.ToolName
}

func (c builtinToolCatalog) enabledSandboxTools(tools []toolPermissionToolset) []string {
	names := c.names()
	enabled := make([]string, 0, len(names))
	for _, name := range names {
		if resolveAgentToolPermission(tools, managedAgentToolName(name)) != resolvedToolPermissionDeny {
			enabled = append(enabled, name)
		}
	}
	return enabled
}

func (c builtinToolCatalog) runtimeTools(tools []toolPermissionToolset) []string {
	if !slices.ContainsFunc(tools, func(toolset toolPermissionToolset) bool {
		return toolset.Type == "agent_toolset_20260401"
	}) {
		return make([]string, 0)
	}
	return c.enabledSandboxTools(tools)
}

func (c builtinToolCatalog) toolPolicies(tools []toolPermissionToolset) map[string]string {
	names := c.names()
	policies := make(map[string]string, len(names))
	for _, name := range names {
		remoteName := managedAgentToolName(name)
		permission := resolveAgentToolPermission(tools, remoteName)
		if permission == resolvedToolPermissionAuto {
			permission = resolvedToolPermissionAsk
		}
		policies[remoteName] = string(permission)
	}
	return policies
}

type runtimeCustomTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func isValidCustomToolInputSchema(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var schema map[string]any
	if err := json.Unmarshal(trimmed, &schema); err != nil || schema == nil {
		return false
	}
	schemaType, _ := schema["type"].(string)
	return schemaType == "object"
}

func isValidRuntimeCustomTool(tool toolPermissionToolset) bool {
	return tool.Type == "custom" &&
		agents.ValidateCustomToolName(tool.Name) == nil &&
		len(tool.Description) >= 1 &&
		len(tool.Description) <= 1024 &&
		isValidCustomToolInputSchema(tool.InputSchema)
}

func runtimeCustomTools(tools []toolPermissionToolset) []runtimeCustomTool {
	custom := make([]runtimeCustomTool, 0)
	seen := make(map[string]struct{})
	for _, tool := range tools {
		if !isValidRuntimeCustomTool(tool) {
			continue
		}
		if _, exists := seen[tool.Name]; exists {
			continue
		}
		seen[tool.Name] = struct{}{}
		custom = append(custom, runtimeCustomTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: copyRawMessage(tool.InputSchema),
		})
	}
	return custom
}

func resolveConfiguredCustomToolName(tools []toolPermissionToolset, toolName string) (string, bool) {
	if agents.ValidateCustomToolName(toolName) != nil {
		return "", false
	}
	for _, tool := range tools {
		if tool.Name == toolName && isValidRuntimeCustomTool(tool) {
			return tool.Name, true
		}
	}
	return "", false
}

func (c builtinToolCatalog) toolEnabled(snapshot json.RawMessage, name string) (bool, error) {
	tools, err := runtimeRootToolsets(snapshot)
	if err != nil {
		return false, err
	}
	permission, _ := resolveToolPermissionFromAgentSnapshot(snapshot, name)
	return permission != resolvedToolPermissionDeny && slices.Contains(c.runtimeTools(tools), name), nil
}
