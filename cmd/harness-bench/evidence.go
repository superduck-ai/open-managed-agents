package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

func (b *bench) manifest(ctx context.Context, s *suite) (map[string]any, error) {
	evidence := map[string]any{"strategy": s.Strategy, "recovery_only": s.RecoveryOnly, "seed": s.Seed, "profile": s.Profile, "build": "go-overlay", "timing": "prod-timing"}
	if s.Rate > 0 {
		evidence["traffic_rps"] = s.Rate
		evidence["traffic_model_ms"] = loadModelDelay.Milliseconds()
	}
	for _, bin := range []string{"oma-server", "oma-harness-worker", "oma-tool-worker"} {
		f, err := os.Open(filepath.Join(b.dir, bin))
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return nil, err
		}
		evidence[bin+"_sha256"] = fmt.Sprintf("%x", h.Sum(nil))
	}
	diff, err := exec.CommandContext(ctx, "git", "diff", "HEAD", "--binary").Output()
	if err != nil {
		return nil, err
	}
	evidence["tracked_diff_sha256"] = fmt.Sprintf("%x", sha256.Sum256(diff))
	kv, err := b.kv.Status(ctx)
	if err != nil {
		return nil, err
	}
	evidence["local_mcp_overlay"] = "exact ephemeral loopback endpoint only"
	evidence["kv_ttl_ms"] = kv.TTL().Milliseconds()
	for i := 0; i < harnessworker.AffinityShardCount; i++ {
		consumer, err := b.stream.Consumer(ctx, harnessworker.TurnsShardConsumerName(i))
		if err != nil {
			return nil, err
		}
		info, err := consumer.Info(ctx)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			b.ackWait = info.Config.AckWait
		}
		if b.ackWait <= 0 || b.ackWait != info.Config.AckWait {
			return nil, errors.New("inconsistent AckWait")
		}
	}
	evidence["ack_wait_ms"] = b.ackWait.Milliseconds()
	return evidence, nil
}

func (b *bench) drain(ctx context.Context) error {
	if err := poll(ctx, 15*time.Second, func() (bool, error) {
		info, err := b.stream.Info(ctx)
		if err != nil {
			return false, err
		}
		return info.State.Msgs == 0, nil
	}); err != nil {
		return fmt.Errorf("pending turns: %w", err)
	}
	deadline := time.Now().Add(2 * b.ackWait)
	fmt.Println("Observing drained stream for", 2*b.ackWait)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
		info, err := b.stream.Info(ctx)
		if err != nil {
			return err
		}
		for _, q := range b.queues {
			status, e := q.Info(ctx)
			if e != nil {
				return e
			}
			if status.State.Msgs != 0 {
				return fmt.Errorf("unexpected backlog in %s: %d", status.Config.Name, status.State.Msgs)
			}
		}
		if info.State.Msgs != 0 {
			return fmt.Errorf("unexpected redelivery after drain: %d messages", info.State.Msgs)
		}
		if time.Now().After(deadline) {
			b.sim.log.add("observations", "drain", info.State)
			return b.ready(ctx)
		}
	}
}
