package probe

import (
	"net/url"
	"testing"
)

func TestLocalMCPIsScopedToSimulator(t *testing.T) {
	const endpoint = "http://127.0.0.1:4321"
	t.Setenv("BENCH_ENDPOINT", endpoint)
	for _, raw := range []string{endpoint + "/mcp?other=1", endpoint + "/other", "http://localhost:4321/mcp", "http://127.0.0.1:4322/mcp", "https://127.0.0.1:4321/mcp"} {
		target, err := url.Parse(raw)
		if err != nil || LocalMCP(target) != nil {
			t.Fatal(raw, err)
		}
	}
	target, err := url.Parse(endpoint + "/mcp")
	if err != nil || LocalMCP(target) == nil {
		t.Fatal(err)
	}
}
