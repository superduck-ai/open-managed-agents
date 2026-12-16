package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestLossProfile(t *testing.T) {
	args := []string{"run", "--profile", "response-loss"}
	for _, extra := range [][]string{{"--case", "F07"}, {"--strategy", "fixed"}, {"--rps", "6"}, {"--rounds", "1"}, {"--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 5 || s.validate() == nil {
		t.Fatal(s, err)
	}
	for i, p := range s.Tasks {
		if p.Turns != 1 || p.Fault != lossCases[i] {
			t.Fatal(p)
		}
	}
}

func TestLostReceiptRequiresRealResponse(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":[{"id":""}]}`, `{"data":[{"id":"one"},{"id":"two"}]}`, `{"data":[{"id":"receipt"}]}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Idempotency-Key") != "input" {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		b := bench{api: api{base: server.URL, client: server.Client()}}
		p := &lossProof{}
		err := b.loseReceipt(context.Background(), "/v1/sessions/session", "input", p)
		server.Close()
		if body == `{"data":[{"id":"receipt"}]}` {
			if err != nil || p.Receipt != "receipt" || p.FaultAt.IsZero() {
				t.Fatal(p, err)
			}
		} else if err == nil {
			t.Fatal(body)
		}
	}
}

func TestLossRequiresExactDeliveryAndWriter(t *testing.T) {
	claim := probe.Event{Point: "claim", Delivery: 2, StreamSequence: 42, PID: 1}
	claim.Lease.Ref.UUID = "turn"
	claim.Lease.Epoch = 1
	commit := claim
	commit.Point = "model-commit"
	stale := commit
	stale.Lease.Epoch = 2
	before := claim
	before.Point = "F07"
	lost := before
	lost.Point = "ack-lost"
	settled := claim
	settled.PID = 2
	settled.Delivery = 3
	settled.Point = "settled"
	settled.SettledState = "completed"
	ack := settled
	ack.Point = "settled-ack"
	confirmed := before
	confirmed.Point = "ack-confirmed"
	missing := confirmed
	missing.Point = "ack-reply-lost"
	check := func(fault string, seq ...probe.Event) error {
		now := time.Now()
		p := lossProof{ModelCalls: 1, Receipt: "receipt", ReceiptChecks: 2, FaultAt: now, RecoveredAt: now.Add(time.Second)}
		return p.auditEvents(fault, "turn", seq)
	}
	wrong := settled
	wrong.StreamSequence++
	old := settled
	old.Delivery = claim.Delivery
	for _, seq := range [][]probe.Event{
		{claim, commit, before, lost, wrong, ack},
		{claim, commit, before, lost, old, ack},
		{claim, stale, before, lost, settled, ack},
		{claim, commit, commit, before, lost, settled, ack},
		{claim, commit, before, lost, ack},
		{claim, commit, before, lost, settled},
		{claim, commit, before, confirmed, missing},
	} {
		if check("ack-request", seq...) == nil {
			t.Fatal(seq)
		}
	}
	if check("ack-reply", claim, commit, before, confirmed, missing, settled, ack) == nil {
		t.Fatal("redelivery after confirmed ACK")
	}
	if err := check("ack-request", claim, commit, before, lost, settled, ack); err != nil {
		t.Fatal(err)
	}
	if err := check("ack-reply", claim, commit, before, confirmed, missing); err != nil {
		t.Fatal(err)
	}
}
