package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type partitionLink struct {
	capture        atomic.Pointer[pgCapture]
	controlReplies bool
	allowChaos     bool
	gate           atomic.Pointer[redisGate]
	chaos          atomic.Pointer[chaosPolicy]
	target         string
	listener       net.Listener
	mu             sync.Mutex
	closed         bool
	refused        int
	active         map[net.Conn]net.Conn
	wg             sync.WaitGroup
}

func openLink(target string) (*partitionLink, error) {
	return newPartitionLink(target, false)
}

func newPartitionLink(target string, controlReplies bool) (*partitionLink, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &partitionLink{controlReplies: controlReplies, target: target, listener: l, active: make(map[net.Conn]net.Conn)}
	p.wg.Go(func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			if p.closed {
				p.refused++
				p.mu.Unlock()
				_ = client.Close()
				continue
			}
			p.active[client] = nil
			dest := p.target
			p.mu.Unlock()
			p.wg.Go(func() { p.forward(client, dest) })
		}
	})
	return p, nil
}

func (p *partitionLink) addr() string { return p.listener.Addr().String() }

func (p *partitionLink) forward(client net.Conn, target string) {
	defer func() {
		_ = client.Close()
		p.mu.Lock()
		delete(p.active, client)
		p.mu.Unlock()
	}()
	upstream, err := net.DialTimeout("tcp", target, 2*time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()
	p.mu.Lock()
	if _, ok := p.active[client]; !ok {
		p.mu.Unlock()
		return
	}
	p.active[client] = upstream
	p.mu.Unlock()
	var request io.Writer = upstream
	var response io.Writer = client
	if c := p.capture.Load(); c != nil {
		stream := &pgStream{capture: c}
		request = pgTap{upstream, stream, false}
		response = pgTap{client, stream, true}
	}
	done := make(chan struct{})
	if p.allowChaos {
		request = chaosWriter{dst: request, link: p, conn: client, peer: upstream, reply: false, done: done}
	}
	go func() {
		_, _ = io.Copy(request, client)
		_ = upstream.Close()
		close(done)
	}()
	dst := response
	if p.controlReplies {
		dst = replyWriter{client, p, done}
	}
	if p.allowChaos {
		dst = chaosWriter{dst: dst, link: p, conn: client, peer: upstream, reply: true, done: done}
	}
	_, _ = io.Copy(dst, upstream)
	_ = client.Close()
	<-done
}

func (p *partitionLink) cut() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.refused = 0
	n := len(p.active)
	for client, upstream := range p.active {
		_ = client.Close()
		if upstream != nil {
			_ = upstream.Close()
		}
		delete(p.active, client)
	}
	return n
}

func (p *partitionLink) denied() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

func (p *partitionLink) heal() {
	p.mu.Lock()
	p.closed = false
	p.mu.Unlock()
}

func (p *partitionLink) close() {
	_ = p.listener.Close()
	p.clearChaos()
	p.releaseReplies()
	p.cut()
	p.wg.Wait()
}

type workerLinks struct {
	pg   *partitionLink
	nats []*partitionLink
}

func (w *workerLinks) close() {
	if w.pg != nil {
		w.pg.close()
	}
	for _, n := range w.nats {
		n.close()
	}
}

func (s *stack) configPath(name string) string {
	if name == "peer" {
		return filepath.Join(s.dir, "peer.json")
	}
	if s.links[name] != nil {
		return filepath.Join(s.dir, name+"-partition.json")
	}
	return filepath.Join(s.dir, "config.json")
}

func (s *stack) workerLinks(settings map[string]any, addr map[string]string) error {
	for _, name := range []string{"w1", "w2", "w3"} {
		w := &workerLinks{}
		s.links[name] = w
		pg, err := openLink(addr["postgres"])
		if err != nil {
			return err
		}
		w.pg = pg
		var urls []string
		for i := 1; i <= 3; i++ {
			n, err := openLink(addr[fmt.Sprintf("nats%d", i)])
			if err != nil {
				return err
			}
			w.nats = append(w.nats, n)
			urls = append(urls, "nats://"+n.addr())
		}
		settings["database"] = map[string]string{"url": "postgresql://bench:bench@" + pg.addr() + "/bench?sslmode=disable"}
		settings["nats"] = map[string]string{"url": strings.Join(urls, ",")}
		if err := writeJSON(s.configPath(name), settings); err != nil {
			return err
		}
	}
	return nil
}

func (w *workerLinks) waitBlocked(ctx context.Context, pg, nats bool) error {
	return poll(ctx, 15*time.Second, func() (bool, error) {
		total := 0
		for _, n := range w.nats {
			total += n.denied()
		}
		return (!pg || w.pg.denied() > 0) && (!nats || total > 0), nil
	})
}

func (s *stack) closeLinks() {
	for _, link := range s.services {
		link.close()
	}
	for _, w := range s.links {
		w.close()
	}
}
