package config

import (
	"testing"
)

func TestBrainRuntimeConfigRejectsRemovedPrewarmSetting(t *testing.T) {
	if _, err := loadConfigTestYAML(t, "environment_runner:\n  brain_sandbox_prewarm: true\n"); err == nil {
		t.Fatal("removed brain_sandbox_prewarm option was still accepted")
	}
}

func TestBrainRuntimeConfigRequiresClaimToken(t *testing.T) {
	if err := validateBrainRuntimeConfig(EnvironmentRunnerConfig{AgentMode: "brain"}, CodeSessionConfig{}); err == nil {
		t.Fatal("brain mode accepted without a claim token file")
	}
	if err := validateBrainRuntimeConfig(EnvironmentRunnerConfig{AgentMode: "sandbox"}, CodeSessionConfig{}); err != nil {
		t.Fatalf("sandbox config: %v", err)
	}
	if err := validateBrainRuntimeConfig(EnvironmentRunnerConfig{AgentMode: "brain"}, CodeSessionConfig{BrainClaimTokenFile: "/run/secrets/brain"}); err != nil {
		t.Fatalf("Brain config: %v", err)
	}
}
