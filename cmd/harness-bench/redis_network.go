package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	redisSlow      = "redis-slow"
	redisBlackhole = "redis-blackhole"
	redisDelay     = 150 * time.Millisecond
)

func redisFault(strategy string) bool {
	return redisCrashFault(strategy) || strategy == redisOutage || strategy == redisSlow || strategy == redisBlackhole
}

type redisGate struct {
	release chan struct{}
	mode    string
	blocks  atomic.Int64
}

func (p *partitionLink) blockReplies(mode string) *redisGate {
	g := &redisGate{release: make(chan struct{}), mode: mode}
	p.gate.Store(g)
	return g
}

func (p *partitionLink) releaseReplies() {
	if g := p.gate.Swap(nil); g != nil {
		close(g.release)
	}
}

type replyWriter struct {
	dst  io.Writer
	link *partitionLink
	done <-chan struct{}
}

func (w replyWriter) Write(data []byte) (int, error) {
	if g := w.link.gate.Load(); g != nil {
		g.blocks.Add(1)
		var timer <-chan time.Time
		if g.mode == redisSlow {
			timer = time.After(redisDelay)
		}
		select {
		case <-w.done:
			return 0, net.ErrClosed
		case <-g.release:
		case <-timer:
		}
	}
	return w.dst.Write(data)
}

type redisNetwork struct {
	Mode                                       string
	Retained                                   []int
	BackendPings, SlowReplies, PeakConnections int
	BlockedWrites                              int64
	DelayMS, MinPingMS, MaxPingMS              int64
}

func (p *redisOutageReport) networkMarkdown() string {
	n := p.Network
	return fmt.Sprintf("\n### %s\n\n%.3f seconds impaired, %d backend PINGs succeeded, %d delayed PONGs, %d read timeouts, %d affected proxy writes, %d peak sampled connections. Global claims %d, direct claims %d, concurrent turns %d. Submit and completion P99 %.2f / %.2f ms. Verified %d affinity owners after recovery. Boundary turns %d.\n", n.Mode, p.Restart.Sub(p.Down).Seconds(), n.BackendPings, n.SlowReplies, p.FailedPings, n.BlockedWrites, n.PeakConnections, p.Offline.Global, p.Offline.Direct, p.Offline.Peak, float64(p.Offline.Submit.P99US)/1000, float64(p.Offline.Completion.P99US)/1000, p.Rebuilt, p.Transitions)
}

func redisPong(c net.Conn, limit time.Duration) error {
	if err := c.SetReadDeadline(time.Now().Add(limit)); err != nil {
		return err
	}
	var buf [7]byte
	count, err := io.ReadFull(c, buf[:])
	if count != 0 && string(buf[:]) != "+PONG\r\n" {
		return errors.New("invalid Redis reply")
	}
	return err
}

func redisPing(c net.Conn) error {
	if err := c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err := io.WriteString(c, "PING\r\n")
	return err
}

func (p *redisOutageReport) sampleReply(c net.Conn) error {
	n := p.Network
	started := time.Now()
	if n.Mode == redisSlow || p.FailedPings == 0 {
		if err := redisPing(c); err != nil {
			return err
		}
	}
	err := redisPong(c, 500*time.Millisecond)
	if n.Mode == redisBlackhole {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("expected Redis read timeout, got %v", err)
		}
		p.FailedPings++
		return nil
	}
	elapsed := time.Since(started)
	if err != nil || elapsed < redisDelay {
		return fmt.Errorf("expected delayed PONG, got %v after %s", err, elapsed)
	}
	if n.SlowReplies == 0 || elapsed.Milliseconds() < n.MinPingMS {
		n.MinPingMS = elapsed.Milliseconds()
	}
	n.MaxPingMS = max(n.MaxPingMS, elapsed.Milliseconds())
	n.SlowReplies++
	return nil
}

func (b *bench) disruptReplies(ctx context.Context, p *redisOutageReport, sessions []*stormTurn) error {
	link := b.services["redis"]
	c, err := net.DialTimeout("tcp", link.addr(), time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = redisPing(c); err != nil {
		return err
	}
	if err = redisPong(c, time.Second); err != nil {
		return err
	}
	backend := redis.NewClient(&redis.Options{Addr: link.target, MaxRetries: -1, ReadTimeout: time.Second})
	defer backend.Close()
	n := &redisNetwork{Mode: b.strategy}
	if n.Mode == redisSlow {
		n.DelayMS = redisDelay.Milliseconds()
	}
	p.Network = n
	p.Stop = time.Now()
	g := link.blockReplies(n.Mode)
	defer link.releaseReplies()
	if err = p.sampleReply(c); err != nil {
		return err
	}
	p.Down = time.Now()
	b.sim.log.add("faults", n.Mode, p.Down)
	if err = p.monitorNetwork(ctx, backend, c, link); err != nil {
		return err
	}
	p.Restart = time.Now()
	n.BlockedWrites = g.blocks.Load()
	link.releaseReplies()
	if n.Mode == redisSlow {
		if err = redisPing(c); err != nil {
			return err
		}
	}
	if err = redisPong(c, time.Second); err != nil {
		return fmt.Errorf("existing connection failed to resume: %w", err)
	}
	if n.Retained, err = b.directory(ctx, backend, sessions); err != nil {
		return err
	}
	p.Up = time.Now()
	b.sim.log.add("faults", n.Mode, p.Up)
	return nil
}

func (p *redisOutageReport) monitorNetwork(ctx context.Context, backend *redis.Client, c net.Conn, link *partitionLink) error {
	n := p.Network
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for time.Since(p.Down) < time.Minute {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if err := backend.Ping(ctx).Err(); err != nil {
				return err
			}
			n.BackendPings++
			link.mu.Lock()
			n.PeakConnections = max(n.PeakConnections, len(link.active))
			link.mu.Unlock()
			if err := p.sampleReply(c); err != nil {
				return err
			}
		}
	}
	if n.BackendPings < 59 || link.gate.Load().blocks.Load() <= int64(n.SlowReplies+1) {
		return errors.New("insufficient Redis fault evidence")
	}
	return nil
}
