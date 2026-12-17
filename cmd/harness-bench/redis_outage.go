package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

const redisOutage = "redis-outage"

type redisOutageReport struct {
	Crash                             *redisCrashProof `json:",omitempty"`
	Network                           *redisNetwork    `json:",omitempty"`
	Stop, Down, Restart, Up           time.Time
	Before, After                     []int
	FailedPings, Transitions, Rebuilt int
	Healthy, Offline, Recovered       redisPhase
}

type redisPhase struct {
	Global, Direct, Peak int
	Completion, Submit   localityLatency
	submits              []int64
	arrivals             []arrival
	elapsed              []int64
}

func (p *redisOutageReport) markdown() string {
	if p == nil {
		return ""
	}
	if p.Network != nil {
		return p.networkMarkdown()
	}
	return p.Crash.markdown() + fmt.Sprintf("\n### Redis outage\n\n%.3f seconds offline, %d failed probes, %d global claims, %d direct claims, %d peak concurrent turns, %.2f ms completion P99. Rebuilt and reused %d directory entries. %d boundary turns excluded from phase statistics.\n", p.Restart.Sub(p.Down).Seconds(), p.FailedPings, p.Offline.Global, p.Offline.Direct, p.Offline.Peak, float64(p.Offline.Completion.P99US)/1000, p.Rebuilt, p.Transitions)
}

func validRedisClaim(claims, commits int, c, m, end probe.Event) bool {
	if claims != 1 || commits != 1 || c.Lease.Ref.UUID == "" || c.Lease.Epoch < 1 || c.Lease != m.Lease {
		return false
	}
	if c.Route == "global" {
		return end.Point == "global-ack" && c.StreamSequence > 0 && c.Delivery > 0
	}
	return c.Route == "direct" && end.Point == "direct-end" && c.StreamSequence == 0 && c.Delivery == 0
}

func (b *bench) redisClient() *redis.Client {
	return redis.NewClient(&redis.Options{Addr: b.services["redis"].addr(), MaxRetries: -1, ReadTimeout: time.Second, DialTimeout: time.Second})
}

func (b *bench) directory(ctx context.Context, c *redis.Client, sessions []*stormTurn) ([]int, error) {
	return b.directoryForWorkers(ctx, c, []string{"w1", "w2", "w3"}, sessions)
}

func (b *bench) directoryForWorkers(ctx context.Context, c *redis.Client, workers []string, sessions []*stormTurn) ([]int, error) {
	store := harnessworker.NewRedisAffinityStore(c)
	owners := map[string]int{}
	for _, name := range workers {
		state, err := b.runtime(name)
		if err != nil || !state.Ready || state.WorkerID != name {
			return nil, fmt.Errorf("worker %s unavailable: %v", name, err)
		}
		inc, err := os.ReadFile(probe.ReadyPath(b.dir, state.PID))
		if err != nil {
			return nil, err
		}
		owners[name+"/"+string(inc)] = state.PID
	}
	ids := make([]int, len(sessions))
	for i, t := range sessions {
		e, ok, err := store.Get(ctx, t.session.UUID)
		ids[i] = owners[e.WorkerID+"/"+e.Incarnation]
		if err != nil || !ok || ids[i] == 0 {
			return nil, fmt.Errorf("missing or stale affinity for %s: %v", t.ID, err)
		}
	}
	return ids, nil
}

func (b *bench) interruptRedis(ctx context.Context, l *localityReport, sessions []*stormTurn) error {
	p := l.Redis
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(l.Start.Add(5 * time.Second * time.Duration(l.Sessions) / time.Duration(2*l.Rate)))):
	}
	c := b.redisClient()
	defer c.Close()
	var err error
	if p.Before, err = b.directory(ctx, c, sessions); err != nil {
		return err
	}
	if b.strategy != redisOutage {
		return b.disruptReplies(ctx, p, sessions)
	}
	if err = b.stopRedis(ctx, p, c); err != nil {
		return err
	}
	return b.holdRedis(ctx, p, c)
}

func (b *bench) stopRedis(ctx context.Context, p *redisOutageReport, c *redis.Client) error {
	var err error
	if err = c.ConfigSet(ctx, "save", "").Err(); err != nil {
		return err
	}
	p.Stop = time.Now()
	if _, err = b.compose(ctx, "stop", "-t", "5", "redis"); err != nil {
		return err
	}
	stopped, err := b.compose(ctx, "ps", "--status", "exited", "--services", "redis")
	if err != nil || stopped != "redis" || c.Ping(ctx).Err() == nil {
		return errors.Join(err, errors.New("Redis stop unconfirmed"))
	}
	b.services["redis"].cut()
	p.Down = time.Now()
	b.sim.log.add("faults", b.strategy, p.Down)
	return nil
}

func (b *bench) holdRedis(ctx context.Context, p *redisOutageReport, c *redis.Client) error {
	var err error
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
			if c.Ping(ctx).Err() == nil {
				return errors.New("Redis available during outage")
			}
			p.FailedPings++
			if time.Since(p.Down) >= time.Minute {
				p.Restart = time.Now()
				if err = b.startService(ctx, "redis", "6379"); err != nil {
					return err
				}
				if err = poll(ctx, 10*time.Second, func() (bool, error) { return c.Ping(ctx).Err() == nil, nil }); err != nil {
					return err
				}
				p.Up = time.Now()
				b.sim.log.add("faults", b.strategy, p.Up)
				return nil
			}
		}
	}
}

func (b *bench) checkRedis(ctx context.Context, l *localityReport, sessions []*stormTurn, rows []localityRow) error {
	for _, t := range sessions {
		if int(t.attempts.Load()) != l.Rounds {
			return fmt.Errorf("session %s model calls %d", t.ID, t.attempts.Load())
		}
	}
	c := b.redisClient()
	defer c.Close()
	var err error
	l.Redis.After, err = b.directory(ctx, c, sessions)
	if err != nil {
		return err
	}
	return l.Redis.audit(rows)
}

func (p *redisPhase) add(r localityRow) {
	if r.Route == "direct" {
		p.Direct++
	} else {
		p.Global++
	}
	p.arrivals = append(p.arrivals, arrival{Start: r.Sent, End: r.End})
	p.submits = append(p.submits, r.SubmitUS)
	p.elapsed = append(p.elapsed, r.End.Sub(r.Sent).Microseconds())
}

func (p *redisOutageReport) validWindow() bool {
	return len(p.Before) > 0 && len(p.Before) == len(p.After) && p.Restart.Sub(p.Down) >= time.Minute && p.Up.After(p.Restart) && p.Down.After(p.Stop)
}

func (p *redisOutageReport) audit(rows []localityRow) error {
	n := len(p.Before)
	if !p.validWindow() {
		return errors.New("incomplete Redis window")
	}
	warm, down, reused := make([]bool, n), make([]bool, n), make([]bool, n)
	owner := make([]int, n)
	if p.Network != nil {
		if len(p.Network.Retained) != n {
			return errors.New("missing retained owners")
		}
		copy(owner, p.Network.Retained)
	}
	var windows [6][]arrival
	for k, r := range rows {
		i := k % n
		switch {
		case r.End.Before(p.Stop):
			p.Healthy.add(r)
			warm[i] = r.Route == "direct" && r.PID == p.Before[i]
		case r.Sent.After(p.Down) && r.End.Before(p.Restart):
			p.Offline.add(r)
			down[i] = true
			if j := int(r.Sent.Sub(p.Down) / (10 * time.Second)); j < len(windows) {
				windows[j] = append(windows[j], arrival{Start: r.Sent, End: r.End})
			}
		case r.Sent.After(p.Up):
			p.Recovered.add(r)
		default:
			p.Transitions++
		}
		if r.End.After(p.Restart) && (p.Network == nil || r.Sent.After(p.Up)) {
			if r.Route == "global" {
				owner[i] = r.PID
				reused[i] = false
			} else if r.Sent.After(p.Up) {
				if owner[i] != r.PID {
					return fmt.Errorf("session %d direct owner differs from global claim", i)
				}
				reused[i] = r.PID == p.After[i]
			}
		}
	}
	if err := p.checkPhases(windows); err != nil {
		return err
	}
	for i := range n {
		if !warm[i] || !down[i] || !reused[i] {
			return fmt.Errorf("session %d: warm=%t offline=%t reused=%t", i, warm[i], down[i], reused[i])
		}
		p.Rebuilt++
	}
	return nil
}

func (p *redisOutageReport) checkPhases(windows [6][]arrival) error {
	for _, phase := range []*redisPhase{&p.Healthy, &p.Offline, &p.Recovered} {
		if len(phase.elapsed) == 0 {
			return errors.New("empty Redis phase")
		}
		phase.Submit = latencyUS(summarize(phase.submits))
		phase.Peak = peakConcurrent(phase.arrivals)
		phase.Completion = latencyUS(summarize(phase.elapsed))
	}
	if p.Offline.Direct != 0 {
		return errors.New("direct claim during Redis outage")
	}
	for j, w := range windows {
		if peakConcurrent(w) < 2 {
			return fmt.Errorf("no concurrent global fallback in window %d", j)
		}
	}
	return nil
}
