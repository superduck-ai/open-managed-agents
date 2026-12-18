package config

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
)

type recordingLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingLogHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *recordingLogHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *recordingLogHandler) WithAttrs([]slog.Attr) slog.Handler {
	return h
}

func (h *recordingLogHandler) WithGroup(string) slog.Handler {
	return h
}

func TestBrainRuntimeConfigAcceptsDeprecatedPrewarmSetting(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			handler := &recordingLogHandler{}
			prev := slog.Default()
			slog.SetDefault(slog.New(handler))
			t.Cleanup(func() {
				slog.SetDefault(prev)
			})

			cfg, err := loadConfigTestYAML(t, fmt.Sprintf("environment_runner:\n  brain_sandbox_prewarm: %t\n", enabled))
			if err != nil {
				t.Fatalf("load config with deprecated brain_sandbox_prewarm=%t: %v", enabled, err)
			}
			if cfg.EnvironmentRunner.BrainSandboxPrewarm == nil || *cfg.EnvironmentRunner.BrainSandboxPrewarm != enabled {
				t.Fatalf("BrainSandboxPrewarm = %v, want %t", cfg.EnvironmentRunner.BrainSandboxPrewarm, enabled)
			}
			var warned bool
			for _, rec := range handler.records {
				if rec.Level != slog.LevelWarn {
					continue
				}
				rec.Attrs(func(attr slog.Attr) bool {
					if attr.Key == "option" && attr.Value.String() == "environment_runner.brain_sandbox_prewarm" {
						warned = true
					}
					return true
				})
			}
			if !warned {
				t.Fatal("expected deprecation warning for environment_runner.brain_sandbox_prewarm")
			}
		})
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
