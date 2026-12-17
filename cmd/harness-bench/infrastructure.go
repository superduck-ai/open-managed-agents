package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func (b *bench) workersReady(n int) bool {
	ready := 0
	for i := 1; i <= max(n, 3); i++ {
		name := "w" + strconv.Itoa(i)
		state, err := b.runtime(name)
		child := b.children[state.PID]
		if err == nil && state.Ready && state.WorkerID == name && child != nil && child.name == name {
			select {
			case <-child.done:
				continue
			default:
				if info, statErr := os.Stat(probe.ReadyPath(b.dir, state.PID)); statErr == nil && info.Size() > 0 {
					ready++
				}
			}
		}
	}
	return ready == n
}

func (b *bench) membership(ctx context.Context, n int) error {
	return poll(ctx, 30*time.Second, func() (bool, error) { return b.workersReady(n), nil })
}

func (b *bench) infrastructure(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	owner, err := t.wait(ctx, "claim", 20*time.Second)
	if err != nil {
		return time.Time{}, err
	}
	if _, err = t.wait(ctx, "partial", 15*time.Second); err != nil {
		return time.Time{}, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return time.Time{}, err
	}
	at := time.Now()
	switch t.Fault {
	case quorumFault:
		err = b.loseQuorum(ctx, t, owner)
	case streamFullFault:
		err = b.exhaustStreams(ctx, t, owner)
	case pgFailoverFault:
		err = b.failoverPG(ctx, t)
	case pgFirst, natsFirst, combinedExpiry:
		err = b.combinedOutage(ctx, t, owner)
	case "pg-restart", "redis-unavailable":
		err = b.restartService(ctx, t)
	case "nats-kill":
		err = b.killLeader(ctx, t)
	case "nats-election":
		err = b.election(ctx, t)
	case "pg-disconnect":
		err = b.disconnect(ctx, t)
	case "scale":
		err = b.scale(ctx, t)
	case "rolling":
		err = b.roll(ctx, t, owner)
	default:
		err = errors.New("unknown infrastructure fault")
	}
	t.release()
	if err != nil {
		return time.Time{}, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return at, err
	}
	if t.infra != nil {
		completed, waitErr := t.wait(ctx, "F07", 90*time.Second)
		if waitErr != nil || completed.Lease.Ref != owner.Lease.Ref {
			return at, errors.Join(waitErr, errors.New("missing completed infrastructure turn"))
		}
		t.infra.Completed = completed.At
		if err = t.verifyWriter(owner); err != nil {
			return at, err
		}
	}
	return at, b.verify(ctx, t, s, []string{id})
}

func (b *bench) canary(ctx context.Context, t *trial, index int) error {
	r, err := b.runOne(ctx, task(fmt.Sprintf("c%x%s", index, t.ID), "baseline", 1))
	b.sim.log.add("canaries", t.ID, r)
	if err == nil {
		t.canaries = append(t.canaries, r.DurationMS)
	}
	return err
}

func (b *bench) pg(ctx context.Context, query string) (int, error) {
	v, err := b.compose(ctx, "exec", "-T", b.activePG(), "psql", "-U", "bench", "-Atc", query)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

const clients = " FROM pg_stat_activity WHERE datname=current_database() AND backend_type='client backend' AND pid<>pg_backend_pid()"

func (b *bench) disconnect(ctx context.Context, t *trial) error {
	n, err := b.pg(ctx, "SELECT count(*) FILTER (WHERE pg_terminate_backend(pid,2000))"+clients)
	if err != nil || n < 1 {
		return errors.Join(err, errors.New("no confirmed PG disconnect"))
	}
	t.confirm(time.Now())
	b.sim.log.add("faults", t.ID, fmt.Sprintf("%d PG connections terminated", n))
	return b.canary(ctx, t, 0)
}

func (b *bench) election(ctx context.Context, t *trial) error {
	info, err := b.stream.Info(ctx)
	if err != nil || info.Cluster == nil || info.Cluster.Leader == "" {
		return errors.Join(err, errors.New("missing leader"))
	}
	old := info.Cluster.Leader
	_, err = b.conn.Request("$JS.API.STREAM.LEADER.STEPDOWN."+info.Config.Name, nil, 5*time.Second)
	if err != nil {
		return err
	}
	err = poll(ctx, 25*time.Second, func() (bool, error) {
		next, e := b.stream.Info(ctx)
		if e != nil || next.Cluster == nil || next.Cluster.Leader == "" || next.Cluster.Leader == old || len(next.Cluster.Replicas) != 2 {
			return false, nil
		}
		for _, peer := range next.Cluster.Replicas {
			if !peer.Current || peer.Offline {
				return false, nil
			}
		}
		t.confirm(time.Now())
		if t.infra != nil {
			t.infra.OldLeader = old
			t.infra.NewLeader = next.Cluster.Leader
			t.infra.Restored = time.Now()
		}
		b.sim.log.add("faults", t.ID, old+" -> "+next.Cluster.Leader)
		return true, nil
	})
	if err != nil {
		return err
	}
	return b.canary(ctx, t, 0)
}

func (b *bench) scale(ctx context.Context, t *trial) error {
	if err := b.start(ctx, "w4"); err != nil {
		return err
	}
	if err := b.membership(ctx, 4); err != nil {
		return err
	}
	t.confirm(time.Now())
	b.sim.log.add("faults", t.ID, "four members converged")
	if err := b.canary(ctx, t, 0); err != nil {
		return err
	}
	state, err := b.runtime("w4")
	if err != nil {
		return err
	}
	return b.retire(ctx, t, state.PID)
}

func (b *bench) retire(ctx context.Context, t *trial, pid int) error {
	p := b.children[pid]
	if p == nil {
		return errors.New("unknown process")
	}
	sig := os.Interrupt
	if claimWindowCase(t.Fault) || drainCase(t.Fault) || t.Fault == "rolling" || b.strategy == scaleMigrationStrategy {
		sig = syscall.SIGTERM
	}
	if err := p.cmd.Process.Signal(sig); err != nil {
		return err
	}
	t.confirm(time.Now())
	if finishInDrain(t.Fault) {
		timer := time.AfterFunc(drainHold, t.release)
		defer timer.Stop()
	}
	select {
	case <-p.done:
		delete(b.children, pid)
		if p.cmd.ProcessState == nil || !p.cmd.ProcessState.Success() {
			return fmt.Errorf("%s failed to exit cleanly: %s", p.name, p.cmd.ProcessState)
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return errors.New("worker did not stop")
	}
	t.confirm(time.Now())
	b.sim.log.add("faults", t.ID, fmt.Sprintf("%s stopped pid=%d", p.name, pid))
	return nil
}

func (b *bench) graceful(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	owner, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	ids := []string{id}
	if directDrain(t.Fault) {
		warm := owner
		end, e := t.wait(ctx, "global-ack", 10*time.Second)
		if e != nil || warm.Route != "global" || end.Lease.Ref != warm.Lease.Ref {
			return zero, errors.Join(e, errors.New("missing drain warmup"))
		}
		nextID, e := b.submit(ctx, "/v1/sessions/"+s.ExternalID, t.Inputs[1])
		if e != nil {
			return zero, e
		}
		ids = append(ids, nextID)
		owner, err = t.wait(ctx, "claim", 10*time.Second)
		if err != nil || owner.Route != "direct" || owner.PID != warm.PID {
			return zero, errors.Join(err, errors.New("missing direct claim after warmup"))
		}
	}
	if repeatDrain(t.Fault) {
		return b.repeatRoll(ctx, t, s, ids, owner)
	}
	point := "partial"
	if b.strategy == "release-timeout" {
		point = "before-work"
	}
	if _, err = t.wait(ctx, point, 15*time.Second); err != nil {
		return zero, err
	}
	p := b.children[owner.PID]
	if p == nil {
		return zero, errors.New("missing owner")
	}
	at := time.Now()
	if err = b.retire(ctx, t, owner.PID); err != nil {
		return zero, err
	}
	if finishInDrain(t.Fault) {
		t.shutdown, err = readShutdown(b.dir, owner.PID, owner.PID, at, time.Now(), owner.At)
	} else {
		err = b.confirmHandoff(ctx, t, owner, at, time.Now())
	}
	if err != nil {
		return at, err
	}
	if err = b.start(ctx, p.name); err != nil {
		return at, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return at, err
	}
	if t.infra != nil {
		completed, waitErr := t.wait(ctx, "F07", 90*time.Second)
		if waitErr != nil || completed.Lease.Ref != owner.Lease.Ref {
			return at, errors.Join(waitErr, errors.New("missing completed infrastructure turn"))
		}
		t.infra.Completed = completed.At
		if err = t.verifyWriter(owner); err != nil {
			return at, err
		}
	}
	if err = b.verify(ctx, t, s, ids); err != nil {
		return at, err
	}
	if drainCase(t.Fault) && b.strategy == "production" {
		return at, t.checkDrain(owner)
	}
	return at, nil
}

func (b *bench) confirmHandoff(ctx context.Context, t *trial, owner probe.Event, at, stopped time.Time) error {
	if b.strategy == "release-timeout" {
		failure, err := t.wait(ctx, "release-timeout", 5*time.Second)
		if err != nil || failure.PID != owner.PID || failure.Lease != owner.Lease {
			return errors.Join(err, errors.New("missing blocked release timeout"))
		}
	}
	released, err := t.wait(ctx, "released", 5*time.Second)
	if err != nil || released.Lease != owner.Lease || released.PID != owner.PID {
		return errors.Join(err, errors.New("shutdown release not confirmed"))
	}
	if t.sentImmediate(owner) != (owner.Route != "direct" && b.strategy != "fixed") {
		return errors.New("unexpected shutdown NAK strategy")
	}
	if t.Fault == "graceful" {
		t.confirmed = released.At
	}
	next, err := t.redelivery(ctx, owner, "claim")
	if err != nil {
		return err
	}
	t.shutdown, err = readShutdown(b.dir, owner.PID, next.PID, at, stopped, next.At)
	if err != nil {
		return err
	}
	t.shutdown.Stages["released"] = released.At
	if !t.shutdown.ordered() {
		return errors.New("unexpected shutdown ordering")
	}
	return nil
}
