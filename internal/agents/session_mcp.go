package agents

import (
	"encoding/json"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func NormalizeSessionMCPServersOverride(raw json.RawMessage, tunnelCfg config.TunnelConfig) (json.RawMessage, error) {
	return normalizeMCPServers(raw, tunnelCfg)
}
