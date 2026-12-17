package main

import (
	"testing"
	"time"
)

func TestCombinedOutageProfile(t *testing.T) {
	for _, profile := range []string{"infra", "locality", "smoke"} {
		if _, err := parse([]string{"run", "--profile", profile, "--strategy", "combined", "--rps", "6"}); err == nil {
			t.Fatal(profile)
		}
	}
	s, err := parse([]string{"run", "--profile", "infra-load", "--strategy", "combined", "--rps", "6"})
	if err != nil || len(s.Tasks) != 3 || s.Tasks[0].Fault != pgFirst || s.Tasks[1].Fault != natsFirst || s.Tasks[2].Fault != combinedExpiry || s.validate() == nil {
		t.Fatal(s, err)
	}
}

func TestCombinedEvidence(t *testing.T) {
	now := time.Now()
	at := func(n int) time.Time { return now.Add(time.Duration(n) * time.Second) }
	c := combinedProof{RedisDown: now, NATSDown: at(1), Killed: at(5), PGUp: at(16), Pending: at(31), Reconnected: at(32), NATSUp: at(33), RedisUp: at(35), Disconnected: 5, Rejected: 1, Buffered: 1}
	p := infraProof{Combined: &c, Down: at(4), RestartRequested: at(14), Restored: c.RedisUp, BeforePG: 1, AfterPG: 2, Completed: at(36), FirstEpoch: 1, FinalEpoch: 2, Claims: 2, Commits: 1}
	for name, breakProof := range map[string]func(*infraProof){
		"missing outage":      func(p *infraProof) { p.Combined = nil },
		"short outage":        func(p *infraProof) { p.RestartRequested = at(13) },
		"no reconnect denied": func(p *infraProof) { p.Combined.Rejected = 0 },
		"no buffered receipt": func(p *infraProof) { p.Combined.Buffered = 0 },
		"unchanged database":  func(p *infraProof) { p.AfterPG = p.BeforePG },
		"late sweep":          func(p *infraProof) { p.Combined.Pending = at(33) },
		"missing kill":        func(p *infraProof) { p.Combined.Killed = time.Time{} },
		"stale epoch":         func(p *infraProof) { p.FinalEpoch = p.FirstEpoch },
		"duplicate commit":    func(p *infraProof) { p.Commits = 2 },
		"stuck turn":          func(p *infraProof) { p.Completed = time.Time{} },
	} {
		proof, window := p, c
		proof.Combined = &window
		breakProof(&proof)
		if proof.valid(combinedExpiry) {
			t.Error(name)
		}
	}
	if p.valid(natsFirst) || !p.valid(combinedExpiry) || !p.valid(pgFirst) {
		t.Fatal(p)
	}
	c.PGUp = at(34)
	if p.valid(pgFirst) || !p.valid(natsFirst) {
		t.Fatal(p)
	}
}
