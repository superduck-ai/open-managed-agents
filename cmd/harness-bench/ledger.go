package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/pricing"
)

const (
	ledgerProfile = "ledger"
	pricedProfile = "ledger-priced"
	closeControl  = "ledger-close"
	closeRollback = "ledger-close-rollback"
)

var ledgerCases = []string{"baseline", closeControl, "rollback-once", closeRollback}

func (s *suite) ledgerProfile() bool { return s.Profile == ledgerProfile || s.Profile == pricedProfile }

func (s *stack) ledgerPricing(settings map[string]any) error {
	path := filepath.Join(s.dir, "bench-prices.json")
	store := pricing.NewStore(config.PricingConfig{SnapshotFile: path}, nil)
	prices := []pricing.CatalogPrice{{Model: "claude-sonnet-4-6", Price: billing.ModelPrice{Source: "openrouter", SourceModel: "claude-sonnet-4-6", SourceCurrency: "USD", Version: "ledger-benchmark", Rates: &billing.Rates{Input: new("3"), Output: new("15")}}, Original: []byte("{}")}}
	if s.providerChaos {
		prices = providerChaosPrices(loadLocalModelIDs())
	}
	if err := store.Replace("openrouter", prices); err != nil {
		return err
	}
	settings["pricing"] = map[string]any{"snapshot_file": path, "read_only": true}
	return nil
}

type ledgerProof struct {
	Armed, Priced, Facts, Forced, Closed, Observed, Ends int
}

func forceClose(fault string) bool { return fault == closeControl || fault == closeRollback }

func (p *ledgerProof) record(turn string, events []probe.Event, history []event) error {
	var owner probe.Event
	for _, e := range events {
		if e.Point == "claim" {
			owner = e
			continue
		}
		if !strings.HasPrefix(e.Point, "ledger-") {
			continue
		}
		if e.Lease.Ref.UUID != turn || e.Lease != owner.Lease || e.PID != owner.PID {
			return errors.New("ledger evidence from different owner")
		}
		switch e.Point {
		case "ledger-priced":
			p.Armed++
			p.Priced++
		case "ledger-unpriced":
			p.Armed++
		case "ledger-facts":
			p.Facts++
		case "ledger-forced":
			p.Forced++
		case "ledger-close-called":
			p.Closed++
		case "ledger-observed":
			p.Observed++
		default:
			return fmt.Errorf("unexpected ledger event %s", e.Point)
		}
	}
	for _, e := range history {
		if e.Type == "span.model_request_end" {
			p.Ends++
		}
	}
	return nil
}

func (p *ledgerProof) check(fault string, priced bool, n int, input, output int64) error {
	wantPrice, wantForced := 0, 0
	if priced {
		wantPrice = n
	}
	if forceClose(fault) {
		wantForced = n
	}
	if p == nil || n < 1 || p.Armed != n || p.Priced != wantPrice || p.Facts != n || p.Forced != wantForced {
		return fmt.Errorf("incomplete ledger controls for %d model calls: %+v", n, p)
	}
	if p.Closed < n || p.Observed != n || p.Ends != n || input != int64(n)*10 || output != int64(n)*5 {
		return fmt.Errorf("ledger mismatch for %d calls: close=%d observe=%d ends=%d tokens=%d/%d", n, p.Closed, p.Observed, p.Ends, input, output)
	}
	return nil
}

func (s *suite) ledgerReport() string {
	if !s.ledgerProfile() {
		return ""
	}
	out := "\n## Model attempt ledger\n\n| Case | Calls | Armed | Priced | Facts | Forced close | Close calls | Observed | End events | Session input/output |\n|---|---|---|---|---|---|---|---|---|---|\n"
	for _, r := range s.Results {
		if r.Loss == nil || r.Loss.Settlement == nil || r.Loss.Settlement.Ledger == nil {
			continue
		}
		q := r.Loss.Settlement
		p := q.Ledger
		out += fmt.Sprintf("| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d/%d |\n", r.Fault, r.Loss.ModelCalls, p.Armed, p.Priced, p.Facts, p.Forced, p.Closed, p.Observed, p.Ends, q.Input, q.Output)
	}
	return out
}
