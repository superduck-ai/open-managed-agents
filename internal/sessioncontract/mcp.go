package sessioncontract

import "encoding/json"

const (
	HeaderHarnessMCPCallID       = "X-OMA-MCP-Call-ID"
	HarnessMCPCallResultMaxBytes = 8 << 20
)

type HarnessMCPToolDefinition struct {
	Name        string          `json:"name"`
	RemoteName  string          `json:"remote_name"`
	ServerName  string          `json:"server_name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	ReadOnly    bool            `json:"read_only,omitempty"`
}

type HarnessMCPToolsResponse struct {
	Tools []HarnessMCPToolDefinition `json:"tools"`
}
