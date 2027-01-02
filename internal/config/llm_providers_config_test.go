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
			"seewo-ai-gateway:8080",
		},
	}
	if err := validateLLMProvidersConfig(EnvironmentProd, cfg); err != nil {
		t.Fatalf("validateLLMProvidersConfig() error = %v", err)
	}
	want := []string{"narrows-gateway.test.seewo.com", "seewo-ai-gateway:8080"}
	if !slices.Equal(cfg.AllowedPrivateHosts, want) {
		t.Fatalf("AllowedPrivateHosts = %v, want %v", cfg.AllowedPrivateHosts, want)
	}
	if err := validateLLMProvidersConfig(EnvironmentDev, LLMProvidersConfig{AllowInsecure: true}); err != nil {
		t.Fatalf("dev allow_insecure error = %v", err)
	}
	if err := validateLLMProvidersConfig(EnvironmentProd, LLMProvidersConfig{AllowInsecure: true}); err == nil {
		t.Fatal("prod allow_insecure succeeded, want error")
	}

	for _, invalid := range [][]string{
		{""},
		{"https://narrows-gateway.test.seewo.com"},
		{"narrows-gateway.test.seewo.com:0"},
		{"narrows-gateway.test.seewo.com:65536"},
		{"*.seewo.com"},
		{"127.0.0.1"},
		{"169.254.169.254"},
		{"100.100.100.200"},
		{"::1"},
		{"::ffff:169.254.169.254"},
		{"seewo-ai-gateway", "SEEWO-AI-GATEWAY:443"},
	} {
		if err := validateLLMProvidersConfig(EnvironmentProd, LLMProvidersConfig{AllowedPrivateHosts: invalid}); err == nil {
			t.Fatalf("validateLLMProvidersConfig(%v) succeeded, want error", invalid)
		}
	}
}
