package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestValidateSandboxCost(t *testing.T) {
	enabled := defaultConfig().SandboxCost
	enabled.APIURL = "https://router.example.test"
	enabled.APIKey = "e2b_key"
	failures := map[string]func(*SandboxCostConfig){
		"缺少 api_key":         func(c *SandboxCostConfig) { c.APIKey = "" },
		"api_url 不是绝对地址":     func(c *SandboxCostConfig) { c.APIURL = "router.example.test" },
		"api_url 非 http(s)":  func(c *SandboxCostConfig) { c.APIURL = "ftp://router.example.test" },
		"api_url 带凭据":        func(c *SandboxCostConfig) { c.APIURL = "https://user:pass@router.example.test" },
		"api_url 带 query":    func(c *SandboxCostConfig) { c.APIURL = "https://router.example.test?x=1" },
		"api_url 带 fragment": func(c *SandboxCostConfig) { c.APIURL = "https://router.example.test#a" },
		"负的 late_days":       func(c *SandboxCostConfig) { c.LateDays = -1 },
		"零间隔":                func(c *SandboxCostConfig) { c.SyncInterval = 0 },
		"非整分钟间隔":             func(c *SandboxCostConfig) { c.SyncInterval = 90 * time.Second },
		"不能整除 60 的间隔":        func(c *SandboxCostConfig) { c.SyncInterval = 7 * time.Minute },
		"超过 30 分钟":           func(c *SandboxCostConfig) { c.SyncInterval = time.Hour },
	}
	for name, change := range failures {
		t.Run(name, func(t *testing.T) {
			cfg := enabled
			change(&cfg)
			if err := ValidateSandboxCost(cfg); err == nil {
				t.Fatal("accepted invalid sandbox_cost config")
			}
		})
	}
	t.Run("默认关闭且不校验", func(t *testing.T) {
		if cfg := defaultConfig().SandboxCost; cfg.Enabled() || ValidateSandboxCost(cfg) != nil {
			t.Fatalf("default = %+v", cfg)
		}
	})
	t.Run("只填地址和密钥即可启用", func(t *testing.T) {
		if err := ValidateSandboxCost(enabled); err != nil || !enabled.Enabled() {
			t.Fatalf("rejected: %v", err)
		}
		if enabled.SyncCron() != "*/1 * * * *" || enabled.CorrectionWindow() != 8*24*time.Hour {
			t.Fatalf("cron = %q window = %v", enabled.SyncCron(), enabled.CorrectionWindow())
		}
	})
	t.Run("YAML 覆盖默认值", func(t *testing.T) {
		input := newYAMLConfig()
		if err := yaml.Unmarshal([]byte("sandbox_cost:\n  api_url: https://router.example.test\n  sync_interval: 5m\n"), &input); err != nil {
			t.Fatal(err)
		}
		if got := input.resolve().SandboxCost; got.APIURL != "https://router.example.test" || got.LateDays != 7 || got.SyncCron() != "*/5 * * * *" {
			t.Fatalf("resolved = %+v", got)
		}
	})
}
