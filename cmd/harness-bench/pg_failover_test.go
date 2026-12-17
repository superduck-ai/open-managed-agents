package main

import (
	"testing"
	"time"
)

func TestPGFailoverProof(t *testing.T) {
	now := time.Now()
	at := func(n int) time.Time { return now.Add(time.Duration(n) * time.Second) }
	f := pgFailoverProof{
		BeforeTimeline:   1,
		AfterTimeline:    2,
		StandbySyncState: "sync",
		Disconnected:     12,
		Rejected:         8,
		ServerReadOnly:   10,
		ReadOnlyStart:    at(4),
		PromotedAt:       at(7),
		OldPrimaryExited: true,
	}
	p := infraProof{
		BeforePG:         100,
		AfterPG:          200,
		Down:             now,
		RestartRequested: at(6),
		Restored:         at(7),
		FirstEpoch:       1,
		FinalEpoch:       2,
		Claims:           2,
		Commits:          1,
		Completed:        at(10),
	}
	for _, bad := range []func(*infraProof, *pgFailoverProof){
		func(_ *infraProof, c *pgFailoverProof) { c.BeforeTimeline = 0 },
		func(_ *infraProof, c *pgFailoverProof) { c.AfterTimeline = 1 },
		func(_ *infraProof, c *pgFailoverProof) { c.StandbySyncState = "async" },
		func(_ *infraProof, c *pgFailoverProof) { c.Disconnected = 0 },
		func(_ *infraProof, c *pgFailoverProof) { c.Rejected = 0 },
		func(_ *infraProof, c *pgFailoverProof) { c.ServerReadOnly = 0 },
		func(_ *infraProof, c *pgFailoverProof) { c.ReadOnlyStart = now },
		func(_ *infraProof, c *pgFailoverProof) { c.PromotedAt = at(6) },
		func(_ *infraProof, c *pgFailoverProof) { c.OldPrimaryExited = false },
		func(ip *infraProof, _ *pgFailoverProof) { ip.Claims = 1 },
		func(ip *infraProof, _ *pgFailoverProof) { ip.FinalEpoch = 1 },
		func(ip *infraProof, _ *pgFailoverProof) { ip.AfterPG = ip.BeforePG },
	} {
		ip := p
		c := f
		bad(&ip, &c)
		ip.PGFailover = &c
		if ip.valid(pgFailoverFault) {
			t.Fatal(ip, c)
		}
	}
	p.PGFailover = &f
	if !p.valid(pgFailoverFault) {
		t.Fatal(p)
	}
}

func TestPGFailoverPlan(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", "infra", "--strategy", "pg-failover"}); err == nil {
		t.Fatal("accepted wrong profile")
	}
	s, err := parse([]string{"run", "--profile", "infra-load", "--strategy", "pg-failover", "--rps", "6"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != pgFailoverFault || s.validate() == nil {
		t.Fatal(s, err)
	}
}
