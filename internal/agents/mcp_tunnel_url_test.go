package agents

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/tunnels"
)

func TestNormalizeMCPServersValidatesConfiguredTunnelTargets(t *testing.T) {
	tunnelCfg := config.TunnelConfig{
		PublicBaseURL: "https://oma.example",
		DomainSuffix:  "tunnel.example",
	}
	validID := "tunnel_0123456789abcdef0123456789abcdef"

	for _, badURL := range []string{
		"https://oma.example/v1/mcp/" + validID + "?x=1",
		"https://oma.example/v1/mcp/" + validID + "/main/extra",
		"https://oma.example/v1/mcp//" + validID,
		"https://oma.example/v1/mcp/TUNNEL_0123456789ABCDEF0123456789ABCDEF",
		"https://oma.example/v1/mcp/tunnel_short",
		"https://oma.example/v1/mcp/" + validID + "0",
		"https://oma.example/v1/mcp/" + validID + "?",
		"https://oma.example/v1/mcp/" + validID + "%2fmain",
		"https://oma.example/v1%2fmcp/" + validID,
		"https://oma.example//v1/mcp/" + validID,
		"https://oma.example/foo/../v1/mcp/" + validID,
		"https://oma.example/v1/./mcp/" + validID,
		"https://oma.example/v1/mcp/%2e%2e/" + validID,
		"https://oma.example/v1/mcp/" + validID + "/UPPER",
		"https://private.tunnel.example/a/b",
		"https://private.tunnel.example/main?x=1",
		"https://private.tunnel.example/UPPER",
	} {
		raw, err := json.Marshal([]map[string]string{{"name": "local", "type": "url", "url": badURL}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = normalizeMCPServers(raw, tunnelCfg)
		if !errors.Is(err, tunnels.ErrInvalidTarget) {
			t.Fatalf("normalizeMCPServers(%q) error = %v, want ErrInvalidTarget", badURL, err)
		}
	}

	for _, goodURL := range []string{
		"https://oma.example/v1/mcp/" + validID,
		"https://oma.example/v1/mcp/" + validID + "/secondary",
		"https://private.tunnel.example",
		"https://private.tunnel.example/main",
		"https://third-party.example/v1/mcp/not-a-tunnel-id?x=1",
		"http://oma.example/v1/mcp/not-a-tunnel-id",
	} {
		raw, err := json.Marshal([]map[string]string{{"name": "peer", "type": "url", "url": goodURL}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := normalizeMCPServers(raw, tunnelCfg); err != nil {
			t.Fatalf("normalizeMCPServers(%q) unexpected error = %v", goodURL, err)
		}
	}

	bareFragment, err := json.Marshal([]map[string]string{{"name": "peer", "type": "url", "url": "https://oma.example/v1/mcp/" + validID + "#"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := normalizeMCPServers(bareFragment, tunnelCfg); err == nil {
		t.Fatal("accepted MCP URL with bare fragment")
	}
}
