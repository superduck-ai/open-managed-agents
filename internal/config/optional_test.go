package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOptionalSectionsFailIndependently(t *testing.T) {
	cfg := Config{OptionalConfigFile: filepath.Join(t.TempDir(), "optional.yaml")}
	const mapping = `llm_providers:
  model_list_capabilities:
    - base_url: https://gateway.example.com
      fields: {context_window: limit}
`
	writeConfigTestContents(t, cfg.OptionalConfigFile, mapping+`    - base_url: https://gateway.example.com/v1
      fields: {context_window: other}
`)
	optional, err := cfg.ReadOptionalConfig()
	if err == nil || len(optional.LLMProviders.fieldsByBaseURL) != 0 {
		t.Fatalf("无效映射不能留下部分索引：%+v, %v", optional, err)
	}
	writeConfigTestContents(t, cfg.OptionalConfigFile, mapping+"pricing: {response_costs: {example: {}}}\n")
	optional, err = cfg.ReadOptionalConfig()
	base, parseErr := ParseLLMProviderBaseURL("https://gateway.example.com")
	if parseErr != nil || err == nil || len(optional.Pricing.ResponseCosts) != 0 || optional.LLMProviders.FieldsForBaseURL(base).ContextWindow != "limit" {
		t.Fatalf("计费校验失败时应保留有效映射：%+v, %v", optional, err)
	}
}

func TestReadOptionalConfigAtDefaultLocation(t *testing.T) {
	mainPath := filepath.Join(t.TempDir(), "config.yaml")
	writeConfigTestYAML(t, mainPath, "")
	t.Setenv(configFileEnv, mainPath)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if optional, err := cfg.ReadOptionalConfig(); err != nil || len(optional.Pricing.ResponseCosts) != 0 {
		t.Fatalf("默认文件缺失时应使用空配置：%+v, %v", optional, err)
	}
	optionalDir := filepath.Join(filepath.Dir(mainPath), "optional")
	if err := os.Mkdir(optionalDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfigTestContents(t, filepath.Join(optionalDir, "optional.yaml"), `pricing:
  response_costs:
    example:
      currency: CNY
      exchange_rate: "7.2"
      protocols:
        messages:
          non_streaming:
            amount_pointer: /receipt/amount
`)
	optional, err := cfg.ReadOptionalConfig()
	if err != nil {
		t.Fatal(err)
	}
	rule := optional.Pricing.ResponseCosts["example"]
	if cost := rule.ExtractFor("messages", false, []byte(`{"receipt":{"amount":"7.2"}}`)); cost == nil || cost.USDCents != 100 {
		t.Fatalf("默认文件中的规则未加载：%+v", cost)
	}
	cfg.OptionalConfigFile = filepath.Join(optionalDir, "override.yaml")
	if optional, err := cfg.ReadOptionalConfig(); !errors.Is(err, os.ErrNotExist) || len(optional.Pricing.ResponseCosts) != 0 {
		t.Fatalf("显式路径应优先，缺失时返回读取错误：%+v, %v", optional, err)
	}
}

func FuzzModelListRulesMatchCanonicalEndpoint(f *testing.F) {
	f.Add("tenant", uint8(0))
	f.Add("tenant-v2", uint8(3))
	f.Fuzz(func(t *testing.T, segment string, variant uint8) {
		if segment == "" || len(segment) > 32 || strings.Trim(segment, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return
		}
		base := "https://gateway.example/tenant-" + segment
		suffix := []string{"", "/", "/v1/", "/v1/chat/completions", "/v1/messages/", "/v1/responses"}[int(variant)%6]
		fields := ModelListFields{ContextWindow: "limits.context"}
		rules := OptionalLLMProvidersConfig{ModelListCapabilities: []ModelListCapabilityRule{
			{BaseURL: base + suffix, Fields: fields},
		}}
		if err := rules.indexModelListFields(); err != nil {
			t.Fatal(err)
		}
		for _, candidate := range []string{base, base + "/v1", base + "//v1/messages/", "https://GATEWAY.example/tenant-" + segment + suffix} {
			parsed, err := ParseLLMProviderBaseURL(candidate)
			if err != nil || rules.FieldsForBaseURL(parsed) != fields {
				t.Fatalf("同一地址未匹配：%q / %q，%v", base+suffix, candidate, err)
			}
		}
		for _, candidate := range []string{"http" + base[5:], base + "-other", strings.Replace(base, ".example", ".example.evil", 1)} {
			parsed, err := ParseLLMProviderBaseURL(candidate)
			if err != nil || rules.FieldsForBaseURL(parsed) != (ModelListFields{}) {
				t.Fatalf("规则误匹配到 %q：%v", candidate, err)
			}
		}
		rules.ModelListCapabilities = append(rules.ModelListCapabilities, ModelListCapabilityRule{BaseURL: base, Fields: fields})
		if err := rules.indexModelListFields(); err == nil {
			t.Fatal("允许多个规则占用同一地址")
		}
	})
}
