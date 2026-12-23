package messages

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

const shadowResponse = `{"id":"msg_cost","type":"message","usage":{"input_tokens":3,"output_tokens":1},"gateway":{"amount":"0.125"}}`

type testTokenLedger struct {
	fail       bool
	observeErr error
	attempts   []db.HarnessLLMAttempt
	evidence   []db.HarnessLLMEvidence
}

func (l *testTokenLedger) ArmHarnessLLM(_ context.Context, a db.HarnessLLMAttempt) error {
	l.attempts = append(l.attempts, a)
	if l.fail {
		return errors.New("unavailable")
	}
	return nil
}
func (l *testTokenLedger) ObserveHarnessLLM(ctx context.Context, _ db.HarnessLLMAttempt, e db.HarnessLLMEvidence) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	l.evidence = append(l.evidence, e)
	return l.observeErr
}

func shadowTestClient(endpoint string, store TokenLedger) *http.Client {
	e := NewDirectExecutor(nil, nil, nil).WithTokenLedger(store).WithUpstreamResolver(func(_ context.Context, _ DirectScope, model string) (llmproviders.Upstream, error) {
		return llmproviders.Upstream{APIBackend: llmproviders.Messages, BaseURL: endpoint, ModelID: "priced", QualifiedModelID: model, APIKey: "test"}, nil
	})
	e.calculator = billing.NewCalculator(map[string]billing.ModelPrice{"test/priced": {Rates: &billing.Rates{Input: new("10000"), Output: new("10000")}}})
	e.calculator.ResponseCosts = map[string]billing.ResponseCostRule{"test": {AmountPointer: "/gateway/amount", Currency: "USD", ExchangeRate: "1"}}
	ref := db.HarnessTurnRef{UUID: uuid.NewString(), OrganizationUUID: uuid.NewString(), WorkspaceUUID: uuid.NewString(), SessionUUID: uuid.NewString()}
	client, _ := e.NewClient(DirectScope{Lease: db.HarnessTurnLease{Epoch: 1, Ref: ref}})
	return client
}

func sendShadowRequest(t *testing.T, client *http.Client) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://oma.direct.internal/v1/messages", strings.NewReader(`{"model":"test/priced","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if err = resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestShadowRetries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, shadowResponse)
	}))
	defer server.Close()
	ledger := &testTokenLedger{fail: true}
	client := shadowTestClient(server.URL, ledger)
	sendShadowRequest(t, client)
	if len(ledger.evidence) != 0 {
		t.Fatal("settled without registration")
	}
	ledger.fail = false
	sendShadowRequest(t, client)
	sendShadowRequest(t, client)
	if len(ledger.attempts) != 3 || len(ledger.evidence) != 2 {
		t.Fatalf("ledger %+v", ledger)
	}
	a, b := ledger.attempts[1], ledger.attempts[2]
	if a.UUID == b.UUID || a.OperationUUID != b.OperationUUID || a.StartID != b.StartID {
		t.Fatal(a, b)
	}
	for _, e := range ledger.evidence {
		if e.Interrupted || e.Usage.InputTokens == nil || *e.Usage.InputTokens != 3 {
			t.Fatalf("evidence %+v", e)
		}
	}
}

func TestShadowPricing(t *testing.T) {
	result := codesessions.ModelRequestResult{Usage: codesessions.ModelRequestUsage{InputTokens: new(int64(3)), OutputTokens: new(int64(1))}}
	a := tokenEvidence(result)
	result.ProviderCost = &billing.ProviderCost{USDCents: 999}
	if b := tokenEvidence(result); b != a {
		t.Fatalf("provider amount changed token evidence: %+v", b)
	}
}

func TestShadowInterruptedStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":7}}}\n\n")
	}))
	defer server.Close()
	ledger := &testTokenLedger{}
	sendShadowRequest(t, shadowTestClient(server.URL, ledger))
	if len(ledger.evidence) != 1 {
		t.Fatal(ledger)
	}
	e := ledger.evidence[0]
	if !e.Interrupted || e.Usage.InputTokens == nil || *e.Usage.InputTokens != 7 {
		t.Fatal(e)
	}
}

func TestLedgerReplayOnClose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, shadowResponse) }))
	defer server.Close()
	ledger := &testTokenLedger{fail: true}
	client := shadowTestClient(server.URL, ledger)
	transport := client.Transport.(*directRoundTripper)
	request := &codesessions.ModelRequest{StartID: "same-start"}
	transport.scope.OnStart = func(context.Context, string, *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
		return request, nil
	}
	for i := range 2 {
		sendShadowRequest(t, client)
		replay := request.LedgerReplay
		if replay == nil || replay.Attempt.UUID != ledger.attempts[i].UUID || replay.Attempt.OperationUUID != transport.operation || replay.Evidence.Interrupted || !replay.Evidence.Usage.Complete() {
			t.Fatalf("attempt %d: missing response evidence", i)
		}
		if (request.LedgerAttemptUUID == "") != ledger.fail {
			t.Fatal("incorrect registration status")
		}
		ledger.fail = false
		ledger.observeErr = context.DeadlineExceeded
	}
	ledger.observeErr = nil
	sendShadowRequest(t, client)
	if request.LedgerReplay != nil || request.LedgerAttemptUUID != ledger.attempts[2].UUID {
		t.Fatal("stale evidence on retry")
	}
}

func TestLedgerFirstArmIsNotReusedOnRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, shadowResponse) }))
	defer server.Close()
	ledger := &testTokenLedger{}
	client := shadowTestClient(server.URL, ledger)
	request := &codesessions.ModelRequest{StartID: "start"}
	var first string
	client.Transport.(*directRoundTripper).scope.OnStart = func(_ context.Context, _ string, a *db.HarnessLLMAttempt) (*codesessions.ModelRequest, error) {
		if first == "" {
			first = a.UUID
			request.LedgerAttemptUUID = first
		}
		return request, nil
	}
	sendShadowRequest(t, client)
	sendShadowRequest(t, client)
	if len(ledger.attempts) != 1 || ledger.attempts[0].UUID == first || ledger.attempts[0].UUID != request.LedgerAttemptUUID || len(ledger.evidence) != 2 {
		t.Fatalf("registrations=%d observations=%d", len(ledger.attempts), len(ledger.evidence))
	}
}
