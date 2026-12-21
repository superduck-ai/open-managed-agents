package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestSandboxLifecycleConfiguration(t *testing.T) {
	for _, value := range []string{"0s", "-1h"} {
		t.Run("reject "+value, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SandboxLifecycle.IdleTimeout = 0
			if err := yaml.Unmarshal([]byte("idle_timeout: "+value), &cfg.SandboxLifecycle); err != nil {
				t.Fatal(err)
			}
			if err := validatePositiveValues(cfg); err == nil {
				t.Fatal("accepted nonpositive idle timeout")
			}
		})
	}
	input := newYAMLConfig()
	if err := yaml.Unmarshal([]byte("sandbox_lifecycle:\n  enabled: false\n  dry_run: false\n  idle_timeout: 2h\n  idle_pause_enabled: true\n  pool_enabled: true\n  pool_max_idle_per_env: 4\n  pool_idle_ttl: 10m\n"), &input); err != nil {
		t.Fatal(err)
	}
	got := input.resolve().SandboxLifecycle
	if got.Enabled || got.DryRun || got.IdleTimeout != 2*time.Hour || !got.IdlePauseEnabled || !got.PoolEnabled || got.PoolMaxIdlePerEnv != 4 || got.PoolIdleTTL != 10*time.Minute {
		t.Fatalf("explicit configuration = %+v", got)
	}
	defaults := newYAMLConfig().resolve().SandboxLifecycle
	if !defaults.Enabled || !defaults.DryRun || defaults.IdleTimeout != 24*time.Hour || defaults.IdlePauseEnabled || defaults.PoolEnabled || defaults.PoolMaxIdlePerEnv != 2 || defaults.PoolIdleTTL != 30*time.Minute {
		t.Fatalf("defaults = %+v", defaults)
	}
	if err := validateSandboxLifecycleConfig(defaults); err != nil {
		t.Fatalf("defaults validation failed: %v", err)
	}
	for name, cfg := range map[string]SandboxLifecycleConfig{
		"pool without enabled":    {Enabled: false, DryRun: false, IdlePauseEnabled: true, PoolEnabled: true},
		"pool with dry run":       {Enabled: true, DryRun: true, IdlePauseEnabled: true, PoolEnabled: true},
		"pool without idle pause": {Enabled: true, DryRun: false, IdlePauseEnabled: false, PoolEnabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateSandboxLifecycleConfig(cfg); err == nil {
				t.Fatalf("accepted invalid sandbox lifecycle config: %+v", cfg)
			}
		})
	}
	if err := validateSandboxLifecycleConfig(SandboxLifecycleConfig{Enabled: true, DryRun: false, IdlePauseEnabled: true, PoolEnabled: true}); err != nil {
		t.Fatalf("valid pool config rejected: %v", err)
	}
}
