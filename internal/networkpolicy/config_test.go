package networkpolicy

import (
	"encoding/json"
	"errors"
	"testing"
)

// ---- 失败场景 ----

func TestParseConfigClassifiesInvalidAllowedHostAsMalformed(t *testing.T) {
	for _, entry := range []string{
		"bad/path",
		"https://example.com",
		"example.com:443",
		"2606:4700:4700::1111",
		"[2606:4700:4700::1111]:443",
		"::ffff:192.0.2.1",
	} {
		raw := `{"type":"limited","allowed_hosts":["` + entry + `"]}`
		_, err := ParseConfig(limitedConfig(t, raw))
		if !errors.Is(err, ErrMalformedConfig) {
			t.Fatalf("entry %q: expected ErrMalformedConfig, got %v", entry, err)
		}
	}
}

func TestParseConfigMalformedJSON(t *testing.T) {
	if _, err := ParseConfig(json.RawMessage(`{"type":`)); !errors.Is(err, ErrMalformedConfig) {
		t.Fatalf("expected ErrMalformedConfig, got %v", err)
	}
}

func TestParseConfigUnknownNetworkingType(t *testing.T) {
	if _, err := ParseConfig(limitedConfig(t, `{"type":"bogus"}`)); !errors.Is(err, ErrUnknownNetworkingType) {
		t.Fatalf("expected ErrUnknownNetworkingType, got %v", err)
	}
}

func TestParseConfigEmptyNetworkingTypeFailsClosed(t *testing.T) {
	if _, err := ParseConfig(limitedConfig(t, `{"type":"","allowed_hosts":["api.example.com"]}`)); !errors.Is(err, ErrUnknownNetworkingType) {
		t.Fatalf("expected ErrUnknownNetworkingType, got %v", err)
	}
}

// ---- 成功场景 ----

func TestParseConfigLimitedFields(t *testing.T) {
	config, err := ParseConfig(limitedConfig(t, `{"type":"limited","allowed_hosts":["a.com","b.com"],"allow_mcp_servers":true,"allow_package_managers":true}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if config.Type != TypeLimited || !config.AllowMCPServers || !config.AllowPackageManagers {
		t.Fatalf("unexpected config: %+v", config)
	}
	patterns := config.AllowedHostPatterns()
	if len(patterns) != 2 || patterns[0] != "a.com" {
		t.Fatalf("unexpected hosts: %v", patterns)
	}
}
