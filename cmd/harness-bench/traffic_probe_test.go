package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

func TestTrafficProbeBurst(t *testing.T) {
	p := task("burst", "baseline", 1)
	p.Traffic = true
	tr := newTrial(p)
	sim := &simulator{log: &ledger{dir: t.TempDir()}}
	sim.active.Store("session", tr)
	send := func(point string) {
		e := probe.Event{Point: point}
		e.Lease.Ref.SessionUUID = "session"
		body, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/probe", bytes.NewReader(body))
		sim.ServeHTTP(httptest.NewRecorder(), req)
	}
	for range 100 {
		send("F01")
		send("F02")
		if len(tr.events) != 0 {
			t.Fatal("unconsumed publication notification")
		}
	}
	send("claim")
	send("model-commit")
	if len(tr.eventsSeen) != 202 || len(tr.events) != 1 || (<-tr.events).Point != "model-commit" || sim.log.err != nil {
		t.Fatal(len(tr.eventsSeen), len(tr.events), sim.log.err)
	}
}
