package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"golang.org/x/sync/errgroup"
)

type resources struct {
	KVConsumers int
	pgActivity
	WorkerRSSKiB, MemoryCacheBytes, DiskCacheBytes int64
	Messages, QueueBytes                           uint64
}

func (b *bench) sample(ctx context.Context, s *suite, id string) error {
	var r resources
	pg, err := b.pgActivity(ctx)
	if err != nil {
		return err
	}
	r.pgActivity = pg
	if s.Profile == "crash" || s.Profile == "rolling" {
		kv, err := b.js.Stream(ctx, "KV_"+harnessworker.WorkersKVBucketName)
		if err != nil {
			return err
		}
		info, err := kv.Info(ctx)
		if err != nil {
			return err
		}
		r.KVConsumers = info.State.Consumers
	}
	for _, stream := range slices.Concat([]jetstream.Stream{b.stream}, b.queues) {
		info, e := stream.Info(ctx)
		if e != nil {
			return e
		}
		r.Messages += info.State.Msgs
		r.QueueBytes += info.State.Bytes
	}
	for _, p := range b.children {
		if !strings.HasPrefix(p.name, "w") {
			continue
		}
		out, e := exec.CommandContext(ctx, "ps", "-o", "rss=", "-p", strconv.Itoa(p.cmd.Process.Pid)).Output()
		if e != nil {
			return e
		}
		rss, e := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
		if e != nil {
			return e
		}
		r.WorkerRSSKiB += rss
		state, e := b.runtime(p.name)
		if e != nil {
			return e
		}
		if state.HistoryCache != nil {
			r.MemoryCacheBytes += state.HistoryCache.MemoryBytes
			r.DiskCacheBytes += state.HistoryCache.DiskBytes
		}
	}
	s.Samples = append(s.Samples, r)
	b.sim.log.add("resources", id, r)
	return nil
}

func (b *bench) soak(ctx context.Context, s *suite) error {
	group, run := errgroup.WithContext(ctx)
	group.SetLimit(16)
	results := make([]outcome, len(s.Tasks))
	start := time.Now()
	sampleAt := start.Add(time.Minute)
	var scheduleErr error
schedule:
	for i, p := range s.Tasks {
		due := start.Add(time.Duration(i) * s.Interval)
		select {
		case <-run.Done():
			scheduleErr = run.Err()
			break schedule
		case <-time.After(time.Until(due)):
		}
		if time.Since(due) >= s.Interval || !group.TryGo(func() error {
			r, err := b.runOne(run, p)
			results[i] = r
			b.sim.log.add("arrivals", p.ID, r)
			return err
		}) {
			scheduleErr = fmt.Errorf("missed scheduled arrival %d", i)
			break
		}
		if !due.Before(sampleAt) {
			if scheduleErr = b.sample(run, s, p.ID); scheduleErr != nil {
				break
			}
			sampleAt = sampleAt.Add(time.Minute)
		}
	}
	err := group.Wait()
	s.Results = slices.DeleteFunc(results, func(r outcome) bool { return r.ID == "" })
	if err != nil || scheduleErr != nil {
		return errors.Join(err, scheduleErr)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(start.Add(s.Duration))):
		return nil
	}
}
