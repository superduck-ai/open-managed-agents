package codesessions

import (
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"testing"
)

func TestModelRequestBillingUsesProxyUsage(t *testing.T) {
	service := &Service{billing: billing.NewCalculator(map[string]billing.ModelPrice{"priced": {Rates: &billing.Rates{Input: new("3"), Output: new("15"), CacheRead: new("0.3"), CacheWrite: new("3.75")}}})}
	usage := ModelRequestUsage{InputTokens: new(int64(1000000)), OutputTokens: new(int64(1000000)), CacheReadInputTokens: new(int64(1000000)), CacheCreationInputTokens: new(int64(1000000))}
	if got := modelRequestBilling(service.billing, "unknown", usage); got != nil {
		t.Fatalf("未定价模型产生账单：%v", got)
	}
	got := modelRequestBilling(service.billing, "priced", usage)
	if got["list_cost"] != "2205" || got["currency"] != "USD" {
		t.Fatalf("代理请求费用错误：%v", got)
	}
}

func TestModelRequestBillingCountsMissingCacheRead(t *testing.T) {
	calculator := billing.NewCalculator(map[string]billing.ModelPrice{
		"priced": {Rates: &billing.Rates{Input: new("3"), Output: new("15")}},
	})
	if !calculator.HasModel("priced") {
		t.Fatal("HasModel(priced) = false")
	}
	got := modelRequestBilling(calculator, "priced", ModelRequestUsage{CacheReadInputTokens: new(int64(1_000_000))})
	if got["list_cost"] != "300" || got["list_cost_micro_cents"] != "300000000" || got["currency"] != "USD" {
		t.Fatalf("缺失缓存读取单价被记成 %v，期望 300 USD", got)
	}
}

func TestModelRequestBillingPreservesSubCentMicroCents(t *testing.T) {
	calculator := billing.NewCalculator(map[string]billing.ModelPrice{
		"deepseek/deepseek-v4-pro": {Rates: &billing.Rates{Input: new("0.789356"), Output: new("1.5687"), CacheRead: new("0.2")}},
	})
	got := modelRequestBilling(calculator, "deepseek/deepseek-v4-pro", ModelRequestUsage{
		InputTokens:  new(int64(2339)),
		OutputTokens: new(int64(134)),
	})
	if got["list_cost"] != "0" || got["list_cost_micro_cents"] != "205651" || got["currency"] != "USD" {
		t.Fatalf("sub-cent billing = %v", got)
	}
}
