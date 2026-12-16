package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type lookupRequest struct {
	id      string
	ctx     context.Context
	entered time.Time
	resume  chan struct{}
}

type parallelProof struct {
	AEntered, BEntered, AReleased, AObserved, OwnerStopped, BReleased time.Time
}

func (p *parallelProof) valid() bool {
	if p == nil || p.AEntered.IsZero() || p.BEntered.IsZero() {
		return false
	}
	return p.AEntered.Before(p.AReleased) && p.BEntered.Before(p.AReleased) && p.AReleased.Before(p.AObserved) && p.AObserved.Before(p.OwnerStopped) && p.OwnerStopped.Before(p.BReleased)
}

func (t *trial) holdLookup(ctx context.Context, id string) bool {
	req := lookupRequest{id, ctx, time.Now(), make(chan struct{})}
	select {
	case t.arrivals <- req:
	case <-ctx.Done():
		return false
	case <-t.gate:
		return false
	}
	select {
	case <-req.resume:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	case <-t.gate:
		return false
	}
}

func (t *trial) waitLookups(ctx context.Context) (lookupRequest, lookupRequest, error) {
	var a, b lookupRequest
	for a.id == "" || b.id == "" {
		select {
		case <-ctx.Done():
			return a, b, fmt.Errorf("F10 requires two simultaneous lookup calls (A=%t B=%t): %w", a.id != "", b.id != "", ctx.Err())
		case req := <-t.arrivals:
			switch {
			case req.id == t.ID+"-a" && a.id == "":
				a = req
			case req.id == t.ID+"-b" && b.id == "":
				b = req
			default:
				return a, b, errors.New("unexpected or duplicate F10 request")
			}
		}
	}
	return a, b, errors.Join(a.ctx.Err(), b.ctx.Err())
}

func (r lookupRequest) release(ctx context.Context) error {
	select {
	case r.resume <- struct{}{}:
		return nil
	case <-r.ctx.Done():
		return fmt.Errorf("%s disconnected before release: %w", r.id, r.ctx.Err())
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *bench) parallelFault(ctx context.Context, t *trial, path string, owner *process) (time.Time, error) {
	var zero time.Time
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	a, second, err := t.waitLookups(wait)
	if err != nil {
		return zero, err
	}
	proof := &parallelProof{AEntered: a.entered, BEntered: second.entered}
	t.parallel = proof
	defer b.sim.log.add("faults", t.ID, proof)
	if err = a.release(ctx); err != nil {
		return zero, err
	}
	proof.AReleased = time.Now()
	first, err := b.waitEvent(ctx, path, "agent.mcp_tool_result")
	if err != nil {
		return zero, err
	}
	if first.Failed || len(first.Content) == 0 || first.Content[0].Text != t.resultText(a.id) {
		return zero, errors.New("partial batch missing first result")
	}
	proof.AObserved = time.Now()
	b.sim.log.add("faults", t.ID, first)
	if err = second.ctx.Err(); err != nil {
		return zero, fmt.Errorf("B ended before fault: %w", err)
	}
	at, err := b.restart(ctx, t, owner)
	if err != nil {
		return zero, err
	}
	proof.OwnerStopped = at
	if err = second.release(ctx); err != nil {
		return zero, err
	}
	proof.BReleased = time.Now()
	if !proof.valid() {
		return zero, errors.New("invalid F10 barrier order")
	}
	return at, nil
}
