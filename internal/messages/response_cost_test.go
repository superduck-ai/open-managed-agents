package messages

import (
	"io"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
)

func TestSessionResponseCost(t *testing.T) {
	rule := &billing.ResponseCostRule{AmountPointer: "/gateway/amount", StreamEvent: "message_stop", Currency: "USD", ExchangeRate: "1"}
	for _, stream := range []bool{false, true} {
		body := `{"id":"msg_cost","type":"message","usage":{"input_tokens":1,"output_tokens":1},"gateway":{"amount":"0.125"}}`
		if stream {
			body = "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cost\"}}\n\ndata: {\"type\":\"message_stop\",\"gateway\":{\"amount\":\"0.125\"}}\n\n"
		}
		o := &responseObservation{streaming: stream, request: &codesessions.ModelRequest{ResponseCost: rule}}
		for _, b := range []byte(body) {
			_, _ = o.Write([]byte{b})
		}
		o.finish()
		if o.result.ProviderCost == nil || o.result.ProviderCost.USDCents != 13 {
			t.Fatalf("stream=%v: %+v", stream, o.result)
		}
	}
}

func TestDirectCallCarriesActualCost(t *testing.T) {
	for _, code := range []string{"", "http_error"} {
		o := &responseObservation{request: &codesessions.ModelRequest{ResponseCost: &billing.ResponseCostRule{AmountPointer: "/gateway/amount", Currency: "USD", ExchangeRate: "1"}}}
		o.result.ErrorType = code
		_, _ = o.Write([]byte(`{"id":"msg_cost","type":"message","usage":{"input_tokens":1000,"output_tokens":1},"gateway":{"amount":"1.25"}}`))
		call := DirectCall{observation: o}
		facts, ok := call.Facts()
		if !ok || facts.ProviderCost == nil || facts.ProviderCost.USDCents != 125 {
			t.Fatalf("code=%q facts=%+v", code, facts)
		}
	}
}

func TestDirectCloseObservesUsageTail(t *testing.T) {
	rule := &billing.ResponseCostRule{AmountPointer: "/gateway/amount", StreamEvent: "message_stop", Currency: "USD", ExchangeRate: "1"}
	o := &responseObservation{streaming: true, request: &codesessions.ModelRequest{ResponseCost: rule}}
	call := DirectCall{observation: o}
	_, _ = o.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cost\"}}\n\n"))
	tail := "data: {\"type\":\"message_stop\",\"gateway\":{\"amount\":\"0.125\"}}\n\n"
	body := directObservedBody{state: &call, ctx: t.Context(), observation: o, ReadCloser: io.NopCloser(strings.NewReader(tail))}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	facts, ok := call.Facts()
	if !ok || facts.ProviderCost == nil || facts.ProviderCost.USDCents != 13 {
		t.Fatalf("missing trailing charge: %+v", facts)
	}
}
