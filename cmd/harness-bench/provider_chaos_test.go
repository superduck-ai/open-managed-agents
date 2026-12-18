package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseProviderChaosSuite(t *testing.T) {
	s, err := parse([]string{"run", "--profile", providerChaosProfile, "--seed", "42"})
	if err != nil {
		t.Fatalf("parse returned error: %v", err)
	}
	if s.Profile != providerChaosProfile || s.Strategy != "production" || len(s.Tasks) != 1 || s.Tasks[0].Fault != providerChaosProfile {
		t.Fatalf("unexpected suite: %+v", s)
	}
}

func TestProviderChaosProofValid(t *testing.T) {
	base := func() *providerChaosProof {
		return &providerChaosProof{
			TransientAttempts:      3,
			TransientInput:         1000,
			TransientOutput:        500,
			TransientModelUSD:      "0.010500",
			TransientEndEvents:     1,
			DeferredAttempts:       2,
			DeferredDelayMS:        6000,
			DeferredMaxEpoch:       2,
			DeferredInput:          1000,
			DeferredOutput:         500,
			DeferredModelUSD:       "0.010500",
			StreamEOFAttempts:      2,
			StreamEOFMaxEpoch:      2,
			StreamEOFInput:         1400,
			StreamEOFOutput:        500,
			StreamEOFModelUSD:      "0.011700",
			StreamEOFMessages:      1,
			AuthFailAttempts:       1,
			AuthFailErrorType:      "model_request_failed_error",
			AuthFailStopReason:     "retries_exhausted",
			AuthFailInput:          0,
			AuthFailOutput:         0,
			AuthFailModelUSD:       "0.000000",
			BudgetPaused:           true,
			BudgetGateRejected:     true,
			BudgetResumed:          true,
			BudgetInput:            2000,
			BudgetOutput:           1000,
			BudgetModelUSD:         "150.000000",
			RealMessagesModel:      "deepseek/deepseek-flash",
			RealMessagesInjected:   1,
			RealMessagesUpstreamOK: 1,
			RealMessagesInput:      12,
			RealMessagesOutput:     4,
			RealMessagesModelUSD:   "0.000005",
			RealOpenAIModel:        "deepseek/deepseek-flash",
			RealOpenAIInjected:     1,
			RealOpenAIUpstreamOK:   1,
			RealOpenAIInput:        14,
			RealOpenAIOutput:       5,
			RealOpenAIModelUSD:     "0.000006",
			AfterCanaryMS:          150,
		}
	}
	if !base().valid() {
		t.Fatal("expected valid proof")
	}
	p1 := base()
	p1.TransientAttempts = 1
	if p1.valid() {
		t.Fatal("expected invalid proof when TransientAttempts != 3")
	}
	p2 := base()
	p2.DeferredDelayMS = 1000
	if p2.valid() {
		t.Fatal("expected invalid proof when DeferredDelayMS < 4500")
	}
	p3 := base()
	p3.AuthFailInput = 100
	if p3.valid() {
		t.Fatal("expected invalid proof when AuthFailInput != 0")
	}
	p4 := base()
	p4.BudgetGateRejected = false
	if p4.valid() {
		t.Fatal("expected invalid proof when BudgetGateRejected == false")
	}
	p5 := base()
	p5.RealOpenAIModelUSD = "0.000000"
	if p5.valid() {
		t.Fatal("expected invalid proof when RealOpenAIModelUSD <= 0")
	}
}

func TestProviderChaosReport(t *testing.T) {
	s := &suite{
		Profile: providerChaosProfile,
		Results: []outcome{{
			Fault: providerChaosProfile,
			ProviderChaos: &providerChaosProof{
				TransientAttempts:      3,
				TransientInput:         1000,
				TransientOutput:        500,
				TransientModelUSD:      "0.010500",
				TransientEndEvents:     1,
				DeferredAttempts:       2,
				DeferredDelayMS:        6020,
				DeferredMaxEpoch:       2,
				DeferredInput:          1000,
				DeferredOutput:         500,
				DeferredModelUSD:       "0.010500",
				StreamEOFAttempts:      2,
				StreamEOFMaxEpoch:      2,
				StreamEOFMessages:      1,
				StreamEOFInput:         1400,
				StreamEOFOutput:        500,
				StreamEOFModelUSD:      "0.011700",
				AuthFailAttempts:       1,
				AuthFailErrorType:      "model_request_failed_error",
				AuthFailStopReason:     "retries_exhausted",
				AuthFailModelUSD:       "0.000000",
				BudgetPaused:           true,
				BudgetGateRejected:     true,
				BudgetResumed:          true,
				BudgetInput:            2000,
				BudgetOutput:           1000,
				BudgetModelUSD:         "150.000000",
				RealMessagesModel:      "deepseek/deepseek-flash",
				RealMessagesInjected:   1,
				RealMessagesUpstreamOK: 1,
				RealMessagesInput:      15,
				RealMessagesOutput:     3,
				RealMessagesModelUSD:   "0.000005",
				RealOpenAIModel:        "deepseek/deepseek-flash",
				RealOpenAIInjected:     1,
				RealOpenAIUpstreamOK:   1,
				RealOpenAIInput:        16,
				RealOpenAIOutput:       4,
				RealOpenAIModelUSD:     "0.000006",
				AfterCanaryMS:          180,
			},
		}},
	}
	md := s.providerChaosReport()
	for _, want := range []string{
		"Transient 429->500->200: attempts=3 usage=1000/500 model_usd=0.010500 ends=1",
		"Deferred Retry-After=6s: attempts=2 delay=6020ms",
		"Mid-stream EOF: attempts=2 max_epoch=2 messages=1 usage=1400/500 model_usd=0.011700",
		"Auth 401 fail-fast: attempts=1 error=model_request_failed_error stop=retries_exhausted",
		"Soft budget gate: paused=true rejected=true resumed=true usage=2000/1000 model_usd=150.000000",
		"Real Messages (deepseek/deepseek-flash): injected=1 upstream_ok=1",
		"Real OpenAI (deepseek/deepseek-flash): injected=1 upstream_ok=1",
		"Canary=180 ms",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("report missing %q in:\n%s", want, md)
		}
	}
}

func TestProviderFaultProxyInjectOnceThenForwards(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("proxied:" + r.URL.Path))
	}))
	defer upstream.Close()

	proxy, stats, err := newProviderFaultProxy(upstream.URL, http.StatusTooManyRequests, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	resp1, err := http.Get(proxy.URL + "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusTooManyRequests || resp1.Header.Get("Retry-After") != "1" {
		t.Fatalf("first response = %d Retry-After=%q, want 429 / 1", resp1.StatusCode, resp1.Header.Get("Retry-After"))
	}

	resp2, err := http.Get(proxy.URL + "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "proxied:/v1/messages" {
		t.Fatalf("second response = %d body=%q", resp2.StatusCode, string(body2))
	}
	if upstreamCalls.Load() != 1 || stats.injectedFaults.Load() != 1 || stats.upstreamOK.Load() != 1 {
		t.Fatalf("unexpected stats: upstream=%d injected=%d ok=%d", upstreamCalls.Load(), stats.injectedFaults.Load(), stats.upstreamOK.Load())
	}
}
