package codesessions

import (
	"encoding/json/v2"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"testing"
	"time"
)

func TestProviderCostFeedsSessionBudget(t *testing.T) {
	service := newTestService(t, nil)
	sink := &brainModelEventSink{}
	service.SetPublicEventSink(sink)
	request := &ModelRequest{StartID: "cost-start", ThreadID: "thread", Model: "test/model", calculator: billing.NewCalculator(map[string]billing.ModelPrice{"test/model": {Rates: &billing.Rates{Input: new("10")}}})}
	result := ModelRequestResult{EndedAt: time.Now(), Usage: ModelRequestUsage{InputTokens: new(int64(1000))}, ProviderCost: &billing.ProviderCost{Amount: "7.2", Currency: "CNY", ExchangeRate: "7.2", USDCents: 100}}
	if err := service.EndModelRequest(t.Context(), request, result); err != nil {
		t.Fatal(err)
	}
	var event modelRequestEvent
	if len(sink.events) != 1 {
		t.Fatalf("事件数错误：%d", len(sink.events))
	}
	if err := json.Unmarshal(sink.events[0], &event); err != nil {
		t.Fatal(err)
	}
	if event.Billing["list_cost"] != "100" || event.Billing["source"] != "provider" || event.ProviderCost == nil || event.ProviderCost.Amount != "7.2" {
		t.Fatalf("预算未采用实际费用：%+v", event)
	}
}

func TestHarnessFinalPreservesTrustedCost(t *testing.T) {
	facts := HarnessModelFacts{ProviderCost: &billing.ProviderCost{USDCents: 100}}
	final := HarnessModelFinal{Facts: facts}
	if got := final.requestResult(&ModelRequest{}); got.ProviderCost != facts.ProviderCost {
		t.Fatal("missing provider cost")
	}
	var wire HarnessModelFacts
	if err := json.Unmarshal([]byte(`{"ProviderCost":{"usd_cents":1},"_provider_cost":{"usd_cents":1}}`), &wire); err != nil || wire.ProviderCost != nil {
		t.Fatalf("unexpected wire cost: %v %v", wire.ProviderCost, err)
	}
}

func TestAbortKeepsObservedUsage(t *testing.T) {
	service := newTestService(t, nil)
	sink := &recordingHarnessModelSink{}
	service.SetPublicEventSink(sink)
	req := previewTestRequest()
	req.calculator = billing.NewCalculator(nil)
	facts := HarnessModelFacts{UpstreamRequestID: "req-1", Usage: ModelRequestUsage{InputTokens: new(int64(12))}, ProviderCost: &billing.ProviderCost{USDCents: 17}}
	service.AbortHarnessModelStream(t.Context(), req, facts)
	if len(sink.events) != 1 || len(sink.events[0]) != 1 {
		t.Fatalf("events=%v", sink.events)
	}
	var event modelRequestEvent
	if err := json.Unmarshal(sink.events[0][0], &event); err != nil {
		t.Fatal(err)
	}
	if event.Error == nil || event.Error.Type != "incomplete_response" || event.Billing != nil || event.ProviderCost != nil || event.Usage == nil || event.Usage.InputTokens == nil || *event.Usage.InputTokens != 12 || event.UpstreamRequestID != "req-1" {
		t.Fatalf("aborted request lost usage: %+v", event)
	}
}

func TestHarnessPriceFrozenBeforeResponse(t *testing.T) {
	service := newTestService(t, nil)
	sink := &recordingHarnessModelSink{}
	service.SetPublicEventSink(sink)
	req := previewTestRequest()
	req.Model = "priced"
	req.calculator = billing.NewCalculator(map[string]billing.ModelPrice{"priced": {Rates: &billing.Rates{Input: new("10"), Output: new("1")}}})
	req.frozenPrice = req.calculator.PriceSnapshot(req.Model)
	req.calculator.Models["priced"].Rates.Input = new("50")
	service.AbortHarnessModelStream(t.Context(), req, HarnessModelFacts{ProviderCost: &billing.ProviderCost{USDCents: 990}, Usage: ModelRequestUsage{InputTokens: new(int64(1000))}})
	var e modelRequestEvent
	if err := json.Unmarshal(sink.events[0][0], &e); err != nil || e.ProviderCost != nil || e.Billing["list_cost"] != "0.010000" || *e.PriceSnapshot.Rates.Input != "10" {
		t.Fatal(err, e)
	}
}
