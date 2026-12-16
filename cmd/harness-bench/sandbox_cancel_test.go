package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSandboxCancelProfile(t *testing.T) {
	args := []string{"run", "--profile", "sandbox-cancel"}
	for _, extra := range [][]string{{"--case", "F09"}, {"--strategy", "fixed"}, {"--rps", "6"}, {"--rounds", "1"}, {"--recovery-only"}} {
		if _, err := parse(append(args, extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	s, err := parse(args)
	if err != nil || len(s.Tasks) != 7 || needsTools(s) || s.validate() == nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.ConvergedAt = &now
	for _, task := range s.Tasks {
		c := cancelProof{AtStop: "cancel_requested", Reason: "user", Turn: "interrupted"}
		p := sandboxProof{UUID: task.ID, Cancel: &c, Attempt: 1, Histories: 2, State: "cancelled", NoReclaim: true, Conflict: true, Retried: true}
		switch task.Fault {
		case cancelBeforeStart:
			c.AtStop = "cancelled"
			p.Retried = false
		case cancelUpload:
			p.State = "succeeded"
			c.InFlight = 1
			p.Effects = 1
		case cancelAfter:
			p.State = "succeeded"
			p.Effects = 1
			c = cancelProof{AtStop: "succeeded", Turn: "completed"}
		case cancelRace:
			c.InFlight = 2
			p.Effects = 1
		case deadlineStop, deadlineSuccess:
			c.Reason = "deadline"
			c.Heartbeats = 18
			c.ElapsedMS = 180050
			c.Turn = "completed"
			if task.Fault == deadlineSuccess {
				p.Effects = 1
				p.State = "succeeded"
			}
		}
		for _, change := range []func(*sandboxProof){
			func(p *sandboxProof) { p.Attempt++ }, func(p *sandboxProof) { p.Effects++ }, func(p *sandboxProof) { p.Conflict = false }, func(p *sandboxProof) { p.NoReclaim = false }, func(p *sandboxProof) { p.Histories-- }, func(p *sandboxProof) { p.State = "running" }, func(p *sandboxProof) { p.Cancel.Turn = "queued" }, func(p *sandboxProof) { p.Cancel.Reason = "invalid" }, func(p *sandboxProof) { p.Cancel.AtStop = "running" },
		} {
			bad, copyProof := p, c
			bad.Cancel = &copyProof
			change(&bad)
			if bad.validCancel(task) {
				t.Fatal(task.Fault, bad)
			}
		}
		if task.deadlineCase() {
			c.ElapsedMS -= 1000
			if p.validCancel(task) {
				t.Fatal("early timeout")
			}
			c.ElapsedMS += 1000
		}
		s.Results = append(s.Results, outcome{ID: task.ID, Fault: task.Fault, Hit: true, Sandbox: &p})
	}
	if err = s.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestCompetingSandboxResults(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		var stopped atomic.Bool
		var uploads atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadAll(r.Body); err != nil || !stopped.Load() {
				w.WriteHeader(400)
				return
			}
			if uploads.Add(1) > 1 && conflict {
				w.WriteHeader(409)
				return
			}
			_ = json.NewEncoder(w).Encode(sandboxClaim{})
		}))
		client := sandboxClient{base: server.URL + "/", call: sandboxClaim{UUID: "example", Attempt: 1}}
		interrupted := client
		interrupted.reason = "stop_requested"
		trial := newTrial(task("demo", cancelRace, 1))
		trial.sandbox = &sandboxProof{Cancel: &cancelProof{}}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err := raceSandboxReports(ctx, trial, client, interrupted, "success", "cancel", func() error {
			if trial.sandbox.Cancel.InFlight != 2 || uploads.Load() != 0 {
				return errors.New("no overlap")
			}
			stopped.Store(true)
			return nil
		})
		cancel()
		server.Close()
		if uploads.Load() != 2 || (err == nil) != conflict {
			t.Fatal(conflict, err, uploads.Load())
		}
	}
}
