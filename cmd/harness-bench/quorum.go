package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

const quorumStream = "BENCH_QUORUM"
const quorumSubject = "bench.quorum.probe"

const quorumStrategy = "quorum"
const quorumFault = "nats-quorum"

type quorumProof struct {
	BeforeSeq, AfterSeq              uint64
	Second, Survivor                 string
	Killed, Pending                  time.Time
	Unavailable, Direct, Stale, Cold int
}

func (s *suite) quorum() bool { return s.Profile == "infra-load" && s.Strategy == quorumStrategy }

func (p *infraProof) countQuorum(r outageRequest) {
	q := p.Quorum
	countOutageRoute(r, q.Killed, p.RestartRequested, &q.Direct, &q.Stale, &q.Cold)
}

func nodesValid(a, b, c string) bool {
	names := []string{a, b, c}
	slices.Sort(names)
	return slices.Equal(names, []string{"nats1", "nats2", "nats3"})
}

func (p *infraProof) validQuorum() bool {
	q := p.Quorum
	if q == nil || !nodesValid(p.OldLeader, q.Second, q.Survivor) || p.NewLeader == "" {
		return false
	}
	writes := q.BeforeSeq > 0 && q.AfterSeq > q.BeforeSeq && q.Unavailable == 2
	expiry := q.Killed.After(p.Down) && q.Pending.After(q.Killed) && p.RestartRequested.After(q.Pending)
	recovery := p.Completed.After(p.RestartRequested) && p.Claims == 2 && p.FinalEpoch > p.FirstEpoch
	return writes && expiry && recovery && q.Direct > 0 && q.Stale > 0 && q.Cold > 0
}

func (b *bench) checkMinority(ctx context.Context, t *trial) error {
	q := t.infra.Quorum
	conn, err := nats.Connect("nats://"+b.services[q.Survivor].addr(), nats.NoReconnect(), nats.IgnoreDiscoveredServers(), nats.Timeout(2*time.Second))
	if err != nil {
		return err
	}
	defer conn.Close()
	js, err := jetstream.New(conn)
	if err != nil {
		return err
	}
	query, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = js.Publish(query, quorumSubject, []byte("minority"))
	if (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, jetstream.ErrNoStreamResponse)) || ctx.Err() != nil || conn.ConnectedServerName() != q.Survivor {
		return fmt.Errorf("unexpected minority write result or server: %v", err)
	}
	if e := conn.FlushTimeout(time.Second); e != nil {
		return e
	}
	b.sim.log.add("faults", t.ID, "surviving Core NATS responsive, three-replica publish unacknowledged: "+err.Error())
	q.Unavailable++
	return nil
}

func (b *bench) quorumAck(ctx context.Context) (uint64, error) {
	ack, err := b.js.Publish(ctx, quorumSubject, []byte("healthy"))
	if err != nil {
		return 0, err
	}
	if ack.Stream != quorumStream || ack.Sequence == 0 {
		return 0, errors.New("missing three-replica publish ACK")
	}
	return ack.Sequence, nil
}

func (b *bench) loseQuorum(ctx context.Context, t *trial, owner probe.Event) error {
	if owner.Route != "direct" || owner.StreamSequence != 0 || b.children[owner.PID] == nil || b.children[owner.PID].name != "w1" {
		return errors.New("expected direct w1 owner")
	}
	p := t.infra
	info, err := b.stream.Info(ctx)
	if err != nil || info.Cluster == nil || len(info.Cluster.Replicas) != 2 {
		return errors.Join(err, errors.New("missing three replicas"))
	}
	peers := info.Cluster.Replicas
	p.OldLeader = info.Cluster.Leader
	q := &quorumProof{Second: peers[0].Name, Survivor: peers[1].Name}
	p.Quorum = q
	if !nodesValid(p.OldLeader, q.Second, q.Survivor) || !peers[0].Current || !peers[1].Current {
		return errors.New("expected synchronized stream before quorum loss")
	}
	if _, err = b.js.CreateStream(ctx, jetstream.StreamConfig{Name: quorumStream, Subjects: []string{quorumSubject}, Replicas: 3}); err != nil {
		return err
	}
	if q.BeforeSeq, err = b.quorumAck(ctx); err != nil {
		return err
	}
	if _, err = b.compose(ctx, "kill", "-s", "SIGKILL", p.OldLeader, q.Second); err != nil {
		return err
	}
	for _, name := range []string{p.OldLeader, q.Second} {
		stopped, e := b.compose(ctx, "ps", "--status", "exited", "--services", name)
		if e != nil || stopped != name {
			return errors.Join(e, fmt.Errorf("unconfirmed exit %s", name))
		}
		b.services[name].cut()
	}
	p.Down = time.Now()
	t.confirm(p.Down)
	if err = b.checkMinority(ctx, t); err != nil {
		return err
	}
	steps := []replacement{{Name: "w1", Old: owner.PID}}
	if err = b.killWave(ctx, t, steps); err != nil {
		return err
	}
	q.Killed = steps[0].Exit
	pendingErr := b.awaitPending(ctx, owner, &q.Pending)
	if pendingErr != nil {
		b.sim.log.add("faults", t.ID, pendingErr.Error())
	}
	minorityErr := b.checkMinority(ctx, t)
	p.RestartRequested = time.Now()
	if err = b.restoreQuorum(ctx, p); err != nil {
		return err
	}
	if err = b.restoreWave(ctx, steps); err != nil {
		return err
	}
	b.resumeLoad()
	return errors.Join(pendingErr, minorityErr, b.canary(ctx, t, 0))
}

func (b *bench) restoreQuorum(ctx context.Context, p *infraProof) error {
	if _, err := b.compose(ctx, "start", p.OldLeader, p.Quorum.Second); err != nil {
		return err
	}
	for _, name := range []string{p.OldLeader, p.Quorum.Second} {
		if err := b.startService(ctx, name, "4222"); err != nil {
			return err
		}
	}
	return poll(ctx, 40*time.Second, func() (bool, error) {
		query, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		info, err := b.stream.Info(query)
		if err != nil || info.Cluster == nil || len(info.Cluster.Replicas) != 2 {
			return false, nil
		}
		a, c := info.Cluster.Replicas[0], info.Cluster.Replicas[1]
		if !nodesValid(info.Cluster.Leader, a.Name, c.Name) || !a.Current || !c.Current || a.Offline || c.Offline {
			return false, nil
		}
		ackCtx, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		seq, e := b.quorumAck(ackCtx)
		if errors.Is(e, jetstream.ErrNoStreamResponse) || errors.Is(e, context.DeadlineExceeded) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		p.Quorum.AfterSeq = seq
		p.NewLeader = info.Cluster.Leader
		p.Restored = time.Now()
		return true, nil
	})
}

func quorumDelivery(e, done probe.Event) bool {
	if e.Route == "direct" {
		return e.Delivery == 0 && e.StreamSequence == 0 && done.Point == "direct-end" && e.PID == done.PID && e.Lease.Ref == done.Lease.Ref && outageCompletion(done)
	}
	return e.Route == "global" && e.StreamSequence > 0 && e.Delivery > 0 && done.Point != "direct-end"
}
