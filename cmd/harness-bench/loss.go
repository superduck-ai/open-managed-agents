package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

var lossCases = []string{"api-reply", "model-reply", "ack-request", "ack-reply", "model-and-ack"}

type lossProof struct {
	Settlement                    *settlementProof `json:"settlement,omitempty"`
	StreamSequence, ClaimDelivery uint64
	Receipt                       string
	ReceiptChecks                 int
	ModelCalls                    int32
	Claims, Commits               int
	Sequence                      []string
	Delivery                      uint64
	FaultAt                       time.Time
	RecoveredAt                   time.Time
}

type lossRun struct {
	t       *trial
	session db.Session
	proof   *lossProof
}

func (t *trial) dropReply(point string) bool {
	switch point {
	case "direct-slot":
		return t.Fault == acceptedLost
	case "direct-held":
		return t.Fault == acceptedStale
	case "ledger-facts":
		return forceClose(t.Fault)
	case "rollback-arm":
		return t.settlement != nil && t.rollbackArms.Add(1) <= rollbackCount(t.Fault)
	case "compact-saved":
		return t.compactSaved.Add(1) == int32(t.rounds()) && t.Fault == compactReply
	case "model-commit":
		return t.Fault == "model-reply" || t.Fault == "model-and-ack"
	case "F07":
		return t.Fault == "ack-request" || t.Fault == "model-and-ack"
	case "ack-confirmed":
		return t.Fault == "ack-reply"
	}
	return false
}

func (b *bench) loseReceipt(ctx context.Context, path, input string, p *lossProof) error {
	var calls atomic.Int32
	var receipt string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 || r.Method != http.MethodPost || r.URL.Path != path+"/events" || r.Header.Get("Idempotency-Key") != input {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, b.base+r.URL.RequestURI(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()
		req.ContentLength = r.ContentLength
		resp, err := b.client.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		var result response
		if resp.StatusCode/100 != 2 || json.NewDecoder(resp.Body).Decode(&result) != nil || len(result.Data) != 1 || result.Data[0].ID == "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		receipt = result.Data[0].ID
		p.FaultAt = time.Now()
		panic(http.ErrAbortHandler)
	}))
	client := b.api
	client.base = proxy.URL
	client.client = proxy.Client()
	_, err := client.submit(ctx, path, input)
	proxy.Close()
	if !errors.Is(err, io.EOF) || calls.Load() != 1 || receipt == "" {
		return errors.Join(err, errors.New("missing confirmed API response loss"))
	}
	p.Receipt = receipt
	return nil
}

func (b *bench) runLoss(ctx context.Context, s *suite) error {
	var runs []lossRun
	var all error
	for _, plan := range s.Tasks {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Println(plan.ID, plan.Fault)
		t := newTrial(plan)
		if b.settlement {
			t.settlement = &settlementProof{}
			if b.ledger {
				t.settlement.Ledger = &ledgerProof{}
			}
		}
		session, err := b.session(ctx, b.agent, "")
		if err != nil {
			return err
		}
		if s.directSettlement() {
			if err = b.pinCacheOwner(ctx, t, session.UUID, "w1"); err != nil {
				return err
			}
		}
		b.sim.active.Store(session.UUID, t)
		b.sim.active.Store(t.ID, t)
		defer b.sim.active.Delete(session.UUID)
		defer b.sim.active.Delete(t.ID)
		run := lossRun{t, session, &lossProof{Settlement: t.settlement}}
		runs = append(runs, run)
		err = run.exercise(ctx, b)
		if t.settlement != nil {
			run.proof.ModelCalls = t.attempts.Load()
		}
		p := run.proof
		result := outcome{ID: t.ID, Fault: t.Fault, Loss: p, Hit: !p.FaultAt.IsZero(), DurationMS: time.Since(t.started).Milliseconds()}
		if err != nil {
			result.Failure = err.Error()
			all = errors.Join(all, fmt.Errorf("%s: %w", plan.Fault, err))
		}
		s.Results = append(s.Results, result)
	}
	drain := b.drain(ctx)
	for i, run := range runs {
		r := &s.Results[i]
		if r.Failure != "" {
			continue
		}
		r.Phases = run.t.summary()
		if r.Fault == "ack-request" || r.Fault == "ack-reply" {
			r.Phases.Completed = nil
		}
		err := run.audit(ctx, b)

		if !r.Loss.FaultAt.IsZero() {
			r.RecoveryMS = r.Loss.RecoveredAt.Sub(r.Loss.FaultAt).Milliseconds()
		}
		if err != nil {
			r.Failure = err.Error()
			all = errors.Join(all, fmt.Errorf("%s: %w", r.Fault, err))
		}
	}
	return errors.Join(all, drain)
}

func (l lossRun) exercise(ctx context.Context, b *bench) error {
	t, p := l.t, l.proof
	defer t.release()
	if t.settlement != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
	}
	path := "/v1/sessions/" + l.session.ExternalID
	if t.Fault == "api-reply" {
		if err := b.loseReceipt(ctx, path, t.Inputs[0], p); err != nil {
			return err
		}
	} else {
		id, err := b.submit(ctx, path, t.Inputs[0])
		if err != nil {
			return err
		}
		p.Receipt = id
	}
	if _, err := t.wait(ctx, "partial", 20*time.Second); err != nil {
		return err
	}
	if err := l.retry(ctx, b, path); err != nil {
		return err
	}
	t.release()
	end := "ack-confirmed"
	switch t.Fault {
	case rollbackLimit:
		end = "failed-ack"
	case "ack-request", "model-and-ack":
		end = "settled-ack"
	case "ack-reply":
		end = "ack-reply-lost"
	}
	done, err := t.wait(ctx, end, 2*b.ackWait+10*time.Second)
	if err != nil {
		return err
	}
	p.RecoveredAt = done.At
	t.mu.Lock()
	for _, e := range t.eventsSeen {
		if p.FaultAt.IsZero() && slices.Contains([]string{"ledger-forced", "model-rollback", "model-reply-lost", "ack-lost", "ack-reply-lost"}, e.Point) {
			p.FaultAt = e.At
		}
	}
	t.mu.Unlock()
	if !p.FaultAt.IsZero() {
		t.confirm(p.FaultAt)
		b.sim.log.add("faults", t.ID, p.FaultAt)
	}
	if err = l.retry(ctx, b, path); err != nil {
		return err
	}
	return b.verify(ctx, t, l.session, []string{p.Receipt})
}

func (l lossRun) retry(ctx context.Context, b *bench, path string) error {
	again, err := b.submit(ctx, path, l.t.Inputs[0])
	if err != nil || again != l.proof.Receipt {
		return errors.Join(err, errors.New("retry changed receipt"))
	}
	l.proof.ReceiptChecks++
	return nil
}
