package config

import (
	"slices"
	"testing"
)

func TestValidateLLMProvidersConfig(t *testing.T) {
	t.Parallel()

	cfg := LLMProvidersConfig{
		AllowedPrivateHosts: []string{
			"Narrows-Gateway.test.seewo.com.",
			"seewo-ai-gateway",
		},
	}
	if err := validateLLMProvidersConfig(cfg); err != nil {
		t.Fatalf("validateLLMProvidersConfig() error = %v", err)
	}
	want := []string{"narrows-gateway.test.seewo.com", "seewo-ai-gateway"}
	if !slices.Equal(cfg.AllowedPrivateHosts, want) {
		t.Fatalf("AllowedPrivateHosts = %v, want %v", cfg.AllowedPrivateHosts, want)
	}

	for _, invalid := range [][]string{
		{""},
		{"https://narrows-gateway.test.seewo.com"},
		{"narrows-gateway.test.seewo.com:443"},
		{"*.seewo.com"},
		{"seewo-ai-gateway", "SEEWO-AI-GATEWAY"},
	} {
		if err := validateLLMProvidersConfig(LLMProvidersConfig{AllowedPrivateHosts: invalid}); err == nil {
			t.Fatalf("validateLLMProvidersConfig(%v) succeeded, want error", invalid)
		}
	}
}
