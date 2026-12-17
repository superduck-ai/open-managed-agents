package main

import (
	"bytes"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"
)

func validNetChaosProofFixture() netChaosProof {
	return netChaosProof{
		JitteredWrites:    120,
		DroppedConns:      4,
		HalfOpenWrites:    24,
		HalfOpenCompleted: true,
		FlapCycles:        netChaosFlapCycles,
		FlapDisconnected:  18,
		FlapRefused:       12,
		RetriedRequests:   6,
		WorkersIntact:     true,
		DuringCanaryMS:    190,
		AfterCanaryMS:     160,
		MultiTurnVerified: netChaosMultiTurns,
		LoadRate:          6,
		LoadTotal:         270,
		LoadVerified:      270,
		LoadMissed:        0,
	}
}

func TestNetChaosProof(t *testing.T) {
	base := validNetChaosProofFixture()
	if !base.valid() {
		t.Fatal("expected valid net-chaos proof")
	}
	var nilProof *netChaosProof
	if nilProof.valid() {
		t.Fatal("accepted nil net-chaos proof")
	}
	for _, mutate := range []func(*netChaosProof){
		func(p *netChaosProof) { p.JitteredWrites = 0 },
		func(p *netChaosProof) { p.DroppedConns = 0 },
		func(p *netChaosProof) { p.HalfOpenWrites = 0 },
		func(p *netChaosProof) { p.HalfOpenCompleted = false },
		func(p *netChaosProof) { p.FlapCycles = 3 },
		func(p *netChaosProof) { p.FlapDisconnected = 0 },
		func(p *netChaosProof) { p.FlapRefused = 0 },
		func(p *netChaosProof) { p.RetriedRequests = 0 },
		func(p *netChaosProof) { p.WorkersIntact = false },
		func(p *netChaosProof) { p.DuringCanaryMS = 0 },
		func(p *netChaosProof) { p.AfterCanaryMS = 0 },
		func(p *netChaosProof) { p.MultiTurnVerified = 5 },
		func(p *netChaosProof) { p.LoadVerified-- },
		func(p *netChaosProof) { p.LoadMissed = 1 },
	} {
		candidate := validNetChaosProofFixture()
		mutate(&candidate)
		if candidate.valid() {
			t.Fatalf("accepted invalid net-chaos proof: %+v", candidate)
		}
	}
}

func TestNetChaosPlan(t *testing.T) {
	for _, bad := range [][]string{
		{"run", "--profile", "net-chaos"},
		{"run", "--profile", "net-chaos", "--rps", "6", "--rounds", "2"},
		{"run", "--profile", "net-chaos", "--rps", "6", "--strategy", "quorum"},
		{"run", "--profile", "net-chaos", "--rps", "6", "--case", "net-chaos"},
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("accepted invalid args %v", bad)
		}
	}
	s, err := parse([]string{"run", "--profile", "net-chaos", "--rps", "6", "--seed", "42"})
	if err != nil || len(s.Tasks) != 1 || s.Tasks[0].Fault != netChaosProfile {
		t.Fatalf("valid net-chaos plan rejected: %+v err=%v", s, err)
	}
}

func TestPartitionLinkChaosModes(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, acceptErr := echo.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	link, err := newPartitionLink(echo.Addr().String(), false)
	if err != nil {
		t.Fatal(err)
	}
	link.allowChaos = true
	defer link.close()
	rng := rand.New(rand.NewPCG(42, 369))

	t.Run("jitter", func(t *testing.T) {
		pol := newChaosPolicy(rng, 25, 30, 0, false)
		link.setChaos(pol)
		defer link.clearChaos()
		c, dialErr := net.Dial("tcp", link.addr())
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer c.Close()
		start := time.Now()
		msg := []byte("ping")
		if _, wErr := c.Write(msg); wErr != nil {
			t.Fatal(wErr)
		}
		buf := make([]byte, len(msg))
		if _, rErr := io.ReadFull(c, buf); rErr != nil {
			t.Fatal(rErr)
		}
		if !bytes.Equal(buf, msg) || time.Since(start) < 20*time.Millisecond || pol.jittered.Load() == 0 {
			t.Fatalf("unexpected jitter result: %q delay=%s jittered=%d", buf, time.Since(start), pol.jittered.Load())
		}
	})

	t.Run("drop", func(t *testing.T) {
		pol := newChaosPolicy(rng, 0, 0, 1000, false)
		link.setChaos(pol)
		defer link.clearChaos()
		c, dialErr := net.Dial("tcp", link.addr())
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer c.Close()
		_, _ = c.Write([]byte("drop"))
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 4)
		if _, rErr := c.Read(buf); rErr == nil || pol.dropped.Load() == 0 {
			t.Fatalf("expected dropped read err=%v dropped=%d", rErr, pol.dropped.Load())
		}
	})

	t.Run("half_open", func(t *testing.T) {
		pol := newChaosPolicy(rng, 0, 0, 0, true)
		link.setChaos(pol)
		c, dialErr := net.Dial("tcp", link.addr())
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer c.Close()
		if _, wErr := c.Write([]byte("stall")); wErr != nil {
			t.Fatal(wErr)
		}
		_ = c.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		buf := make([]byte, 5)
		_, rErr := c.Read(buf)
		if netErr, ok := rErr.(net.Error); !ok || !netErr.Timeout() || pol.halfOpened.Load() == 0 {
			t.Fatalf("expected half-open timeout err=%v halfOpened=%d", rErr, pol.halfOpened.Load())
		}
		link.clearChaos()
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		if _, rErr = c.Read(buf); rErr == nil {
			t.Fatal("expected EOF/reset after clearing half-open")
		}
	})
}
