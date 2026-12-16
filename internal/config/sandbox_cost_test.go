package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestValidateSandboxCost(t *testing.T) {
	enabled := defaultConfig().SandboxCost
	enabled.Source = SandboxCostSourceE2BRouter
	enabled.E2BRouter.APIURL = "https://router.example.test"
	enabled.E2BRouter.APIKey = "e2b_key"
	failures := map[string]SandboxCostConfig{
		"未知数据源":        withSandboxCost(enabled, func(c *SandboxCostConfig) { c.Source = "estimate" }),
		"缺少 api_url":   withSandboxCost(enabled, func(c *SandboxCostConfig) { c.E2BRouter.APIURL = "" }),
		"缺少 api_key":   withSandboxCost(enabled, func(c *SandboxCostConfig) { c.E2BRouter.APIKey = "" }),
		"负的 late_days": withSandboxCost(enabled, func(c *SandboxCostConfig) { c.E2BRouter.LateDays = -1 }),
		"非整分钟间隔":       withSandboxCost(enabled, func(c *SandboxCostConfig) { c.SyncInterval = 90 * time.Second }),
		"不能整除 60 的间隔":  withSandboxCost(enabled, func(c *SandboxCostConfig) { c.SyncInterval = 7 * time.Minute }),
		"超过 60 分钟":     withSandboxCost(enabled, func(c *SandboxCostConfig) { c.SyncInterval = 2 * time.Hour }),
		"非正请求超时":       withSandboxCost(enabled, func(c *SandboxCostConfig) { c.RequestTimeout = 0 }),
		"非正同步超时":       withSandboxCost(enabled, func(c *SandboxCostConfig) { c.SyncRequestTimeout = 0 }),
		"非正缓存 TTL":     withSandboxCost(enabled, func(c *SandboxCostConfig) { c.CacheTTL = -time.Second }),
	}
	for name, cfg := range failures {
		t.Run(name, func(t *testing.T) {
			if err := ValidateSandboxCost(cfg); err == nil {
				t.Fatal("accepted invalid sandbox_cost config")
			}
		})
	}
	for _, source := range []string{"", SandboxCostSourceNone} {
		t.Run("关闭时不校验其他字段 "+source, func(t *testing.T) {
			cfg := SandboxCostConfig{Source: source}
			if err := ValidateSandboxCost(cfg); err != nil || cfg.Enabled() {
				t.Fatalf("disabled config rejected: %v", err)
			}
		})
	}
	t.Run("默认值启用后合法", func(t *testing.T) {
		if err := ValidateSandboxCost(enabled); err != nil || !enabled.Enabled() {
			t.Fatalf("default config rejected: %v", err)
		}
		if enabled.RequestTimeout != 800*time.Millisecond || enabled.CacheTTL != 30*time.Second || enabled.E2BRouter.LateDays != 7 || enabled.SyncCron() != "*/15 * * * *" {
			t.Fatalf("defaults = %+v cron %q", enabled, enabled.SyncCron())
		}
	})
	t.Run("YAML 覆盖默认值", func(t *testing.T) {
		input := newYAMLConfig()
		document := "sandbox_cost:\n  source: e2b_router\n  e2b_router:\n    api_url: https://router.example.test\n  sync_interval: 5m\n  request_timeout: 500ms\n"
		if err := yaml.Unmarshal([]byte(document), &input); err != nil {
			t.Fatal(err)
		}
		got := input.resolve().SandboxCost
		if !got.Enabled() || got.E2BRouter.APIURL != "https://router.example.test" || got.E2BRouter.LateDays != 7 ||
			got.SyncCron() != "*/5 * * * *" || got.RequestTimeout != 500*time.Millisecond || got.CacheTTL != 30*time.Second {
			t.Fatalf("resolved = %+v", got)
		}
	})
}

func withSandboxCost(cfg SandboxCostConfig, change func(*SandboxCostConfig)) SandboxCostConfig {
	change(&cfg)
	return cfg
}
