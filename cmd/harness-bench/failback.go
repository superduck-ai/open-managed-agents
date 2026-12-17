package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
)

func (b *bench) runtime(name string) (harnessworker.RuntimeState, error) {
	var state harnessworker.RuntimeState
	data, err := os.ReadFile(b.dir + "/" + name + ".json")
	if err != nil {
		return state, err
	}
	return state, json.Unmarshal(data, &state)
}

func (b *bench) pinCacheOwner(ctx context.Context, t *trial, session, name string) error {
	client, err := redisclient.Open(ctx, b.redisURL)
	if err != nil {
		return err
	}
	defer client.Close()
	store := harnessworker.NewRedisAffinityStore(client)
	return poll(ctx, 10*time.Second, func() (bool, error) {
		state, err := b.runtime(name)
		if err != nil || !state.Ready || state.WorkerID != name || b.children[state.PID] == nil {
			return false, nil
		}
		incarnation, err := os.ReadFile(probe.ReadyPath(b.dir, state.PID))
		if err != nil || len(incarnation) == 0 {
			return false, nil
		}
		entry := harnessworker.AffinityEntry{WorkerID: name, Incarnation: string(incarnation), UpdatedAt: time.Now()}
		if err = store.Set(ctx, session, entry); err != nil {
			return false, err
		}
		b.sim.log.add("faults", t.ID, "test affinity target "+name)
		return true, nil
	})
}

func (b *bench) cacheRound(ctx context.Context, t *trial, s db.Session, n int) (*process, string, error) {
	start := time.Now()
	id, err := b.submit(ctx, "/v1/sessions/"+s.ExternalID, t.Inputs[n])
	if err != nil {
		return nil, id, err
	}
	claim, err := t.wait(ctx, "claim", 70*time.Second)
	if err != nil {
		return nil, id, err
	}
	p := b.children[claim.PID]
	if p == nil {
		return nil, id, errors.New("unknown cache owner")
	}
	b.sim.log.add("faults", t.ID, claim)
	if claim.Delivery > 1 {
		t.redeliveries++
		b.sim.log.add("observations", t.ID, fmt.Sprintf("round %d first claim delivery %d after %s", n+1, claim.Delivery, time.Since(start)))
	}
	if n == 3 {
		if _, err = t.wait(ctx, "load", 10*time.Second); err != nil {
			return nil, id, err
		}
		source := "l1_memory"
		if t.Fault == "failback-l2" {
			source = "l2_jsonl"
		}
		if err = b.verifyCache(ctx, t, s.UUID, p, source); err != nil {
			return nil, id, err
		}
		t.release()
	}
	point := "global-ack"
	if claim.Route == "direct" {
		point = "direct-end"
	}
	if n > 0 && point != "direct-end" {
		return nil, id, errors.New("expected cache owner direct delivery")
	}
	end, err := t.wait(ctx, point, 15*time.Second)
	if err == nil && (end.PID != claim.PID || end.Lease.Ref != claim.Lease.Ref || point == "direct-end" && end.SettledState != "completed") {
		err = errors.New("invalid cache round completion")
	}
	if err != nil {
		return nil, id, err
	}
	err = poll(ctx, 5*time.Second, func() (bool, error) { state, e := b.runtime(p.name); return e == nil && state.ActiveLoops == 0, nil })
	return p, id, err
}

func (b *bench) verifyCache(ctx context.Context, t *trial, session string, p *process, source string) error {
	return poll(ctx, 5*time.Second, func() (bool, error) {
		state, err := b.runtime(p.name)
		if err != nil {
			return false, err
		}
		if state.PID != p.cmd.Process.Pid || state.HistoryCache == nil || state.HistoryCache.LastLoad == nil {
			return false, nil
		}
		load := state.HistoryCache.LastLoad
		if load.SessionUUID != session {
			return false, nil
		}
		b.sim.log.add("observations", t.ID, load)
		if t.Fault == "failback-corrupt" {
			if load.Source != "postgres" || load.SyncMode != "cold_load" || load.ReusedMsgs != 0 || load.PGRowsFetched == 0 {
				return false, fmt.Errorf("expected cold recovery: %+v", load)
			}
			return true, nil
		}
		if load.Source != source || load.SyncMode != "delta_sync" || load.ReusedMsgs == 0 || load.PGRowsFetched == 0 {
			return false, fmt.Errorf("expected %s delta recovery, got %+v", source, load)
		}
		return true, nil
	})
}

func (b *bench) failback(ctx context.Context, t *trial, s db.Session) (time.Time, error) {
	var zero time.Time
	original, first, err := b.cacheRound(ctx, t, s, 0)
	if err != nil {
		return zero, err
	}
	if t.Fault == "failback-l1" {
		err = original.cmd.Process.Signal(syscall.SIGSTOP)
		defer original.cmd.Process.Signal(syscall.SIGCONT)
	} else {
		err = original.stop()
		delete(b.children, original.cmd.Process.Pid)
	}
	if err != nil {
		return zero, err
	}
	at := time.Now()
	if t.Fault == "failback-corrupt" {
		name := jsonl.EncodeThreadFilename(s.UUID)
		path := filepath.Join(b.dir, original.name, name[:2], name+".jsonl.zstd")
		info, e := os.Stat(path)
		if e != nil || info.Size() == 0 {
			return zero, errors.Join(e, errors.New("cache missing"))
		}
		if err = os.WriteFile(path, []byte("invalid zstd frame"), 0600); err != nil {
			return zero, err
		}
		b.sim.log.add("faults", t.ID, fmt.Sprintf("corrupted %s cache (%d bytes)", name, info.Size()))
	}
	target := "w1"
	if original.name == target {
		target = "w2"
	}
	if err = b.pinCacheOwner(ctx, t, s.UUID, target); err != nil {
		return zero, err
	}
	if t.Fault == "failback-corrupt" {
		if err = b.canary(ctx, t, 0); err != nil {
			return at, err
		}
	}
	ids := []string{first}
	var second *process
	for i := 1; i <= 2; i++ {
		other, id, e := b.cacheRound(ctx, t, s, i)
		if e != nil {
			return zero, e
		}
		if other.name != target || second != nil && second != other {
			return zero, errors.New("failed to establish stable replacement")
		}
		second = other
		ids = append(ids, id)
	}
	if t.Fault == "failback-l1" {
		err = original.cmd.Process.Signal(syscall.SIGCONT)
	} else {
		err = b.start(ctx, original.name)
	}
	if err != nil {
		return zero, err
	}
	if err = b.pinCacheOwner(ctx, t, s.UUID, original.name); err != nil {
		return zero, err
	}
	owner, last, err := b.cacheRound(ctx, t, s, 3)
	if err != nil {
		return zero, err
	}
	if owner.name != original.name || (owner == original) != (t.Fault == "failback-l1") {
		return zero, errors.New("original owner did not regain session")
	}
	return at, b.verify(ctx, t, s, append(ids, last))
}
