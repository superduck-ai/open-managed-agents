package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"
)

const (
	hookProfile  = "webhook"
	hookLost     = "hook-response-lost"
	hookFailures = "hook-503"
	hookRestart  = "hook-restart"
	hookGap      = "hook-before-enqueue"
	hookType     = "session.status_idled"
)

var hookCases = []string{hookLost, hookFailures, hookRestart, hookGap}

type hookProof struct {
	Session, IdleEvent, EventID string
	Statuses                    []int
	Attempts                    []time.Time
	Effects                     int
	Published                   uint64
	OldPID, NewPID              int
	Redelivered                 bool
	Empty                       bool
}

type hookReceiver struct {
	mu       sync.Mutex
	verifier *standardwebhooks.Webhook
	endpoint string
	routes   map[string]*hookDelivery
	applied  map[string]bool
	err      error
}

type hookDelivery struct {
	fault  string
	proof  hookProof
	digest [32]byte
}

func (b *bench) subscribeHook(ctx context.Context, h *hookReceiver, url string) error {
	r, err := b.request(ctx, "/v1/webhooks", "", struct {
		URL    string   `json:"url"`
		Events []string `json:"enabled_events"`
	}{url, []string{hookType}})
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var endpoint struct {
		ID     string `json:"id"`
		Secret string `json:"signing_secret"`
	}
	if err = json.NewDecoder(r.Body).Decode(&endpoint); err != nil {
		return err
	}
	wh, err := standardwebhooks.NewWebhook(endpoint.Secret)
	if err != nil || endpoint.ID == "" {
		return errors.New("invalid bench webhook subscription")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.verifier, h.endpoint = wh, endpoint.ID
	return nil
}

func (h *hookReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	h.mu.Lock()
	defer h.mu.Unlock()
	var e webhooks.Event
	if err != nil || r.Method != "POST" || h.verifier == nil || h.verifier.Verify(body, r.Header) != nil || json.Unmarshal(body, &e) != nil || e.Type != "event" || e.ID == "" || r.Header.Get("webhook-id") != e.ID || e.Data.Type != hookType || h.routes[e.Data.ID] == nil {
		h.err = errors.New("invalid signed webhook or unknown session")
		w.WriteHeader(400)
		return
	}
	d := h.routes[e.Data.ID]
	code, err := d.receive(e.ID, body, h.applied, time.Now())
	if err != nil {
		h.err = err
		w.WriteHeader(400)
		return
	}
	if code == 0 {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			h.err = err
			return
		}
		conn.Close()
		return
	}
	w.WriteHeader(code)
}

func (d *hookDelivery) receive(id string, body []byte, applied map[string]bool, now time.Time) (int, error) {
	p := &d.proof
	hash := sha256.Sum256(body)
	if len(p.Attempts) == 0 {
		p.EventID, d.digest = id, hash
	}
	if p.EventID != id || d.digest != hash {
		return 0, errors.New("webhook identity or body changed on retry")
	}
	n := len(p.Attempts)
	code := http.StatusNoContent
	if d.fault == hookFailures && n < 2 || d.fault == hookRestart && n == 0 {
		code = http.StatusServiceUnavailable
	} else {
		if !applied[id] {
			applied[id] = true
			p.Effects++
		}
		if d.fault == hookLost && n == 0 {
			code = 0
		}
	}
	p.Statuses = append(p.Statuses, code)
	p.Attempts = append(p.Attempts, now)
	return code, nil
}

func (h *hookReceiver) add(session, fault string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routes[session] = &hookDelivery{fault: fault}
}

func (h *hookReceiver) snapshot(session string) (hookProof, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.routes[session].proof
	p.Statuses = slices.Clone(p.Statuses)
	p.Attempts = slices.Clone(p.Attempts)
	return p, h.err
}

func (p *hookProof) validate(fault string) error {
	if p == nil || p.Session == "" || p.IdleEvent == "" || !p.Empty {
		return errors.New("missing idle history or webhook queue not drained")
	}
	if fault == hookGap && p.Redelivered && p.Published == 0 && len(p.Attempts) == 0 {
		return errors.New("committed idle event missing from JetStream after terminal turn redelivery")
	}
	if p.EventID == "" || p.Published != 1 || p.Effects != 1 || len(p.Attempts) != len(p.Statuses) {
		return errors.New("expected one queued notification and one receiver effect")
	}
	want := []int{204}
	switch fault {
	case hookLost:
		want = []int{0, 204}
	case hookFailures:
		want = []int{503, 503, 204}
	case hookRestart:
		if p.OldPID <= 0 || p.NewPID <= 0 || p.OldPID == p.NewPID {
			return errors.New("missing API replacement")
		}
		want = []int{503, 204}
	case hookGap:
		if !p.Redelivered {
			return errors.New("missing terminal redelivery")
		}
	default:
		return errors.New("unknown webhook case")
	}
	if !slices.Equal(p.Statuses, want) {
		return fmt.Errorf("unexpected HTTP attempts %v", p.Statuses)
	}
	for i := 1; i < len(p.Attempts); i++ {
		if p.Attempts[i].Sub(p.Attempts[i-1]) < 5*time.Second {
			return errors.New("premature webhook retry")
		}
	}
	return nil
}
