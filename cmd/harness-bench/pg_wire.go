package main

import (
	"encoding/binary"
	"errors"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
)

type pgCapture struct {
	mu    sync.Mutex
	edges map[uint32][]pgEdge
}
type pgEdge struct {
	At    int64
	State byte
}
type pgStream struct {
	capture   *pgCapture
	pid       atomic.Uint32
	header    [5]byte
	used      int
	remaining int
	key       [4]byte
}
type pgTap struct {
	dest     io.Writer
	stream   *pgStream
	response bool
}

func (t pgTap) Write(p []byte) (int, error) {
	now := time.Now().UnixNano()
	if t.response {
		t.stream.receive(p, now)
	} else {
		t.stream.send(now)
	}
	return t.dest.Write(p)
}

func (w *pgStream) send(at int64) { w.record(at, 0) }
func (w *pgStream) record(at int64, state byte) {
	pid := w.pid.Load()
	if pid == 0 {
		return
	}
	c := w.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.edges == nil {
		c.edges = make(map[uint32][]pgEdge)
	}
	c.edges[pid] = append(c.edges[pid], pgEdge{at, state})
}

func (w *pgStream) receive(p []byte, at int64) {
	for len(p) > 0 {
		if w.used < 5 {
			n := copy(w.header[w.used:], p)
			w.used += n
			p = p[n:]
			if w.used < 5 {
				return
			}
			w.remaining = int(binary.BigEndian.Uint32(w.header[1:])) - 4
			if w.remaining < 0 {
				w.pid.Store(0)
				w.remaining = 0
				w.used = 0
				return
			}
		}
		n := min(len(p), w.remaining)
		switch w.header[0] {
		case 'K':
			if w.remaining > 4 && w.remaining <= 8 {
				copy(w.key[8-w.remaining:], p[:n])
			}
		case 'Z':
			if w.remaining == 1 && n == 1 {
				w.record(at, p[0])
			}
		}
		w.remaining -= n
		p = p[n:]
		if w.remaining == 0 {
			if w.header[0] == 'K' {
				w.pid.Store(binary.BigEndian.Uint32(w.key[:]))
			}
			w.used = 0
		}
	}
}

type pgSplit struct {
	LockedClient, Client, Commit, After, Other, LongestGap, GapStart, Sent, Ready int64
}

func splitClaim(c pooltrace.Sticky, edges []pgEdge) (pgSplit, error) {
	var s pgSplit
	var wait int64
	invalid := errors.New("incomplete Claim wire sequence")
	if c.Acquired <= 0 || c.Tx < c.Acquired || c.Locked < c.Tx || c.Locked > c.Finish || c.Released > c.End || c.Released <= c.Finish {
		return s, invalid
	}
	for _, e := range edges {
		if e.At < c.Acquired || e.At > c.Released || s.Ready != 0 {
			return s, invalid
		}
		switch e.State {
		case 'T':
			if wait != 0 || s.Sent != 0 || s.Client == 0 && e.At > c.Tx {
				return s, invalid
			}
			wait = e.At
		case 0:
			if wait == 0 {
				continue
			}
			gap := e.At - wait
			if gap < 0 {
				return s, invalid
			}
			if gap > s.LongestGap {
				s.LongestGap = gap
				s.GapStart = wait
			}
			s.Client += gap
			s.LockedClient += max(0, e.At-max(wait, c.Locked))
			wait = 0
			if e.At >= c.Finish {
				s.Sent = e.At
			}
		case 'I':
			if s.Sent == 0 || e.At < s.Sent {
				return s, invalid
			}
			s.Ready = e.At
		default:
			return s, invalid
		}
	}
	if s.Ready == 0 {
		return s, invalid
	}
	s.Commit = s.Ready - s.Sent
	s.After = c.Released - s.Ready
	s.Other = c.Released - c.Acquired - s.Client - s.Commit - s.After
	if s.Other < 0 {
		return s, invalid
	}
	return s, nil
}

type wireReport struct {
	Hold, LockedClient, Client, Commit, After, Other    localityLatency
	Slow, ClientMajority, AfterMajority, CommitMajority int
}

func (p *wireReport) measure(c pooltrace.Sticky, capture *pgCapture, m stickySamples) (pgSplit, error) {
	capture.mu.Lock()
	edges := capture.edges[c.Backend]
	capture.mu.Unlock()
	lo := sort.Search(len(edges), func(i int) bool { return edges[i].At >= c.Acquired })
	hi := sort.Search(len(edges), func(i int) bool { return edges[i].At > c.Released })
	if hi <= lo {
		return pgSplit{}, errors.New("missing Claim wire edges")
	}
	s, err := splitClaim(c, edges[lo:hi])
	if err != nil {
		return s, err
	}
	hold := c.Released - c.Acquired
	m.add(&p.Hold, hold)
	m.add(&p.Client, s.Client)
	m.add(&p.LockedClient, s.LockedClient)
	m.add(&p.Commit, s.Commit)
	m.add(&p.After, s.After)
	m.add(&p.Other, s.Other)
	if hold >= int64(50*time.Millisecond) {
		p.Slow++
		switch {
		case s.Client > hold/2:
			p.ClientMajority++
		case s.Commit > hold/2:
			p.CommitMajority++
		case s.After > hold/2:
			p.AfterMajority++
		}
	}
	return s, nil
}
