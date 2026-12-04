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
	if err := yaml.Unmarshal([]byte("sandbox_lifecycle:\n  enabled: false\n  dry_run: true\n  idle_timeout: 2h\n  idle_pause_enabled: false\n  idle_pause_grace: 1s\n  pool_enabled: false\n  pool_max_idle_per_env: 4\n  pool_idle_ttl: 10m\n"), &input); err != nil {
		t.Fatal(err)
	}
	got := input.resolve().SandboxLifecycle
	if got.Enabled || !got.DryRun || got.IdleTimeout != 2*time.Hour || got.IdlePauseEnabled || got.IdlePauseGrace != time.Second || got.PoolEnabled || got.PoolMaxIdlePerEnv != 4 || got.PoolIdleTTL != 10*time.Minute {
		t.Fatalf("explicit configuration = %+v", got)
	}
	defaults := newYAMLConfig().resolve().SandboxLifecycle
	if !defaults.Enabled || defaults.DryRun || defaults.IdleTimeout != 15*time.Minute || !defaults.IdlePauseEnabled || defaults.IdlePauseGrace != 0 || !defaults.PoolEnabled || defaults.PoolMaxIdlePerEnv != 2 || defaults.PoolIdleTTL != 30*time.Minute {
		t.Fatalf("defaults = %+v", defaults)
	}
}
