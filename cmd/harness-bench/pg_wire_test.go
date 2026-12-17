package main

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

func TestWireClaim(t *testing.T) {
	c := pooltrace.Sticky{Acquired: 10, Tx: 25, Locked: 45, Finish: 50, Released: 90, End: 100}
	for _, bad := range [][]pgEdge{nil, {{20, 'T'}, {60, 0}}, {{20, 'T'}, {45, 'I'}}, {{20, 'T'}, {60, 0}, {95, 'I'}}} {
		if _, err := splitClaim(c, bad); err == nil {
			t.Fatal("accepted incomplete transaction")
		}
	}
	s, err := splitClaim(c, []pgEdge{{12, 0}, {20, 'T'}, {30, 0}, {40, 'T'}, {60, 0}, {80, 'I'}})
	if err != nil || s.LockedClient != 15 || s.Client != 30 || s.Commit != 20 || s.After != 10 || s.Other != 20 {
		t.Fatal(s, err)
	}
}

func TestWireFragment(t *testing.T) {
	p := &pgCapture{}
	w := pgStream{capture: p}
	for _, b := range []byte("K\x00\x00\x00\x0c\x00\x00\x00\x05abcdD\x00\x00\x00\x06xxZ\x00\x00\x00\x05T") {
		w.receive([]byte{b}, 11)
	}
	w.send(13)
	w.receive([]byte("Z\x00\x00\x00\x05I"), 14)
	if e := p.edges[5]; len(e) != 3 || e[0].State != 'T' || e[1].At != 13 || e[2].State != 'I' {
		t.Fatal(e)
	}
}
