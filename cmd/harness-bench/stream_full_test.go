package main

import (
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

func TestStreamFullProof(t *testing.T) {
	now := time.Now()
	at := func(n int) time.Time { return now.Add(time.Duration(n) * time.Second) }
	f := streamFullProof{
		TurnsLimit:         64 << 20,
		TurnsBytes:         64<<20 - 128,
		TurnsAfterBytes:    0,
		ResumesLimit:       64 << 20,
		ResumesBytes:       64<<20 - 128,
		ResumesAfterBytes:  0,
		TurnsFilled:        70,
		ResumesFilled:      70,
		ProbeRejected:      4,
		ServerRejected:     12,
		PGUnpublishedTurns: 20,
		PGPendingWakes:     1,
		Killed:             at(2),
		Pending:            at(33),
		Direct:             10,
		Stale:              10,
		Cold:               10,
	}
	p := infraProof{
		Down:             now,
		RestartRequested: at(34),
		Restored:         at(35),
		FirstEpoch:       1,
		FinalEpoch:       2,
		Claims:           2,
		Commits:          1,
		Completed:        at(40),
	}
	for _, bad := range []func(*streamFullProof){
		func(c *streamFullProof) { c.TurnsFilled = 0 },
		func(c *streamFullProof) { c.ResumesFilled = 0 },
		func(c *streamFullProof) { c.ProbeRejected = 3 },
		func(c *streamFullProof) { c.ServerRejected = 0 },
		func(c *streamFullProof) { c.PGUnpublishedTurns = 0 },
		func(c *streamFullProof) { c.PGPendingWakes = 0 },
		func(c *streamFullProof) { c.TurnsAfterBytes = c.TurnsBytes },
		func(c *streamFullProof) { c.ResumesAfterBytes = c.ResumesBytes },
		func(c *streamFullProof) { c.Pending = at(35) },
		func(c *streamFullProof) { c.Killed = at(34) },
		func(c *streamFullProof) { c.Direct = 0 },
		func(c *streamFullProof) { c.Stale = 0 },
		func(c *streamFullProof) { c.Cold = 0 },
	} {
		c := f
		bad(&c)
		p.StreamFull = &c
		if p.valid(streamFullFault) {
			t.Fatal(c)
		}
	}
	p.StreamFull = &f
	if !p.valid(streamFullFault) {
		t.Fatal(p)
	}
}

func TestStreamFullPlan(t *testing.T) {
	if _, err := parse([]string{"run", "--profile", "infra", "--strategy", "jetstream-full"}); err == nil {
		t.Fatal("accepted wrong profile")
	}
	s, err := parse([]string{"run", "--profile", "infra-load", "--strategy", "jetstream-full", "--rps", "6"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != streamFullFault || s.validate() == nil {
		t.Fatal(s, err)
	}
}

func TestIsStreamFullError(t *testing.T) {
	if !isStreamFullError(&jetstream.APIError{ErrorCode: 10077, Description: "maximum bytes exceeded"}) {
		t.Fatal("expected 10077 maximum bytes exceeded to match")
	}
	for _, err := range []error{
		nil,
		errors.New("other"),
		&jetstream.APIError{ErrorCode: 10077, Description: "maximum messages exceeded"},
		&jetstream.APIError{ErrorCode: 10078, Description: "maximum bytes exceeded"},
	} {
		if isStreamFullError(err) {
			t.Fatalf("unexpected match for %v", err)
		}
	}
}
