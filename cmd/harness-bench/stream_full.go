package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

const (
	streamFullStrategy  = "jetstream-full"
	streamFullFault     = "nats-full"
	turnsFillSubject    = "oma.harness.turns.v1.bench.fill.pad"
	turnsProbeSubject   = "oma.harness.turns.v1.bench.fill.probe"
	resumesFillSubject  = "oma.harness.resumes.v1.bench.fill.pad"
	resumesProbeSubject = "oma.harness.resumes.v1.bench.fill.probe"
	natsErrStreamFull   = jetstream.ErrorCode(10077)
)

type streamFullProof struct {
	TurnsLimit, TurnsBytes, TurnsAfterBytes       uint64
	ResumesLimit, ResumesBytes, ResumesAfterBytes uint64
	TurnsFilled, ResumesFilled                    uint64
	ProbeRejected, ServerRejected                 int
	PGUnpublishedTurns, PGPendingWakes            int
	Killed, Pending                               time.Time
	Direct, Stale, Cold                           int
}

func (s *suite) streamFull() bool {
	return s.Profile == "infra-load" && s.Strategy == streamFullStrategy
}

func isStreamFullError(err error) bool {
	apiErr, ok := errors.AsType[*jetstream.APIError](err)
	return ok && apiErr.ErrorCode == natsErrStreamFull && strings.Contains(apiErr.Description, "maximum bytes exceeded")
}

func countOutageRoute(r outageRequest, killed, restartRequested time.Time, direct, stale, cold *int) {
	if !r.Start.After(killed) || r.Accepted.Before(r.Start) || !r.Accepted.Before(restartRequested) {
		return
	}
	if r.Target == "w2" && r.Route == "direct" && r.Claimed.After(r.Start) && r.Completed.After(r.Claimed) && r.Completed.Before(restartRequested) {
		*direct++
	}
	if r.Route == "global" && r.Claimed.After(restartRequested) {
		switch r.Target {
		case "w1":
			*stale++
		case "":
			*cold++
		}
	}
}

func (p *infraProof) countStreamFull(r outageRequest) {
	f := p.StreamFull
	countOutageRoute(r, f.Killed, p.RestartRequested, &f.Direct, &f.Stale, &f.Cold)
}

func (p *infraProof) validStreamFull() bool {
	f := p.StreamFull
	if f == nil {
		return false
	}
	turnsFull := f.TurnsLimit > 0 && f.TurnsBytes > 0 && f.TurnsBytes <= f.TurnsLimit && f.TurnsFilled > 0 && f.TurnsAfterBytes < f.TurnsBytes
	resumesFull := f.ResumesLimit > 0 && f.ResumesBytes > 0 && f.ResumesBytes <= f.ResumesLimit && f.ResumesFilled > 0 && f.ResumesAfterBytes < f.ResumesBytes
	rejected := f.ProbeRejected == 4 && f.ServerRejected > 0 && f.PGUnpublishedTurns > 0 && f.PGPendingWakes >= 1
	expiry := f.Killed.After(p.Down) && f.Pending.After(f.Killed) && p.RestartRequested.After(f.Pending)
	recovery := p.Completed.After(p.RestartRequested) && p.Claims == 2 && p.FinalEpoch > p.FirstEpoch
	return turnsFull && resumesFull && rejected && expiry && recovery && f.Direct > 0 && f.Stale > 0 && f.Cold > 0
}

func (b *bench) checkStreamRejected(ctx context.Context, probeSubject string) error {
	_, err := b.js.Publish(ctx, probeSubject, make([]byte, 256))
	if !isStreamFullError(err) {
		return fmt.Errorf("expected stream full rejection on %s, got: %v", probeSubject, err)
	}
	return nil
}

func (b *bench) fillStreamToLimit(ctx context.Context, stream jetstream.Stream, fillSubject, probeSubject string) (limit, used, filled uint64, err error) {
	info, err := stream.Info(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	if info.Config.Discard != jetstream.DiscardNew || info.Config.Retention != jetstream.WorkQueuePolicy || info.Config.Replicas != 3 || info.Config.MaxBytes <= 0 {
		return 0, 0, 0, fmt.Errorf("unexpected stream config for %s: discard=%s retention=%s replicas=%d max_bytes=%d", info.Config.Name, info.Config.Discard, info.Config.Retention, info.Config.Replicas, info.Config.MaxBytes)
	}
	limit = uint64(info.Config.MaxBytes)
	for _, size := range []int{960 << 10, 64 << 10, 8 << 10, 1 << 10, 128} {
		payload := make([]byte, size)
		for {
			if _, pubErr := b.js.Publish(ctx, fillSubject, payload); pubErr != nil {
				if isStreamFullError(pubErr) {
					break
				}
				return 0, 0, 0, pubErr
			}
			filled++
		}
	}
	pad := make([]byte, 128)
	err = poll(ctx, 5*time.Second, func() (bool, error) {
		cur, infoErr := stream.Info(ctx)
		if infoErr != nil {
			return false, infoErr
		}
		if cur.State.Msgs > filled {
			return false, nil
		}
		if probeErr := b.checkStreamRejected(ctx, probeSubject); probeErr == nil {
			used = cur.State.Bytes
			return true, nil
		}
		for {
			if _, pubErr := b.js.Publish(ctx, fillSubject, pad); pubErr != nil {
				if isStreamFullError(pubErr) {
					break
				}
				return false, pubErr
			}
			filled++
		}
		return false, nil
	})
	if err != nil {
		return 0, 0, 0, err
	}
	if err = b.checkStreamRejected(ctx, probeSubject); err != nil {
		return 0, 0, 0, err
	}
	return limit, used, filled, nil
}

func countFileOccurrences(path, substr string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strings.Count(string(data), substr), nil
}

func (b *bench) exhaustStreams(ctx context.Context, t *trial, owner probe.Event) error {
	if owner.Route != "direct" || owner.StreamSequence != 0 || b.children[owner.PID] == nil || b.children[owner.PID].name != "w1" {
		return errors.New("expected direct w1 owner")
	}
	resumesStream, err := b.js.Stream(ctx, harnessworker.ResumesStreamName)
	if err != nil {
		return err
	}
	purged := false
	defer func() {
		if purged {
			return
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = b.stream.Purge(cleanCtx, jetstream.WithPurgeSubject(turnsFillSubject))
		_ = resumesStream.Purge(cleanCtx, jetstream.WithPurgeSubject(resumesFillSubject))
	}()
	p := t.infra
	f := &streamFullProof{}
	p.StreamFull = f
	if f.TurnsLimit, f.TurnsBytes, f.TurnsFilled, err = b.fillStreamToLimit(ctx, b.stream, turnsFillSubject, turnsProbeSubject); err != nil {
		return err
	}
	f.ProbeRejected++
	if f.ResumesLimit, f.ResumesBytes, f.ResumesFilled, err = b.fillStreamToLimit(ctx, resumesStream, resumesFillSubject, resumesProbeSubject); err != nil {
		return err
	}
	f.ProbeRejected++
	p.Down = time.Now()
	t.confirm(p.Down)
	b.sim.log.add("faults", t.ID, fmt.Sprintf("streams full turns=%d/%d (%d msgs) resumes=%d/%d (%d msgs)", f.TurnsBytes, f.TurnsLimit, f.TurnsFilled, f.ResumesBytes, f.ResumesLimit, f.ResumesFilled))
	steps := []replacement{{Name: "w1", Old: owner.PID}}
	if err = b.killWave(ctx, t, steps); err != nil {
		return err
	}
	f.Killed = steps[0].Exit
	pendingErr := b.awaitPending(ctx, owner, &f.Pending)
	if pendingErr != nil {
		b.sim.log.add("faults", t.ID, pendingErr.Error())
	}
	var probeErr error
	for _, subject := range []string{turnsProbeSubject, resumesProbeSubject} {
		if e := b.checkStreamRejected(ctx, subject); e != nil {
			probeErr = errors.Join(probeErr, e)
		} else {
			f.ProbeRejected++
		}
	}
	var backlogErr error
	if f.PGUnpublishedTurns, err = b.pg(ctx, "SELECT count(*) FROM harness_turns WHERE published_at IS NULL"); err != nil {
		backlogErr = errors.Join(backlogErr, err)
	}
	if f.PGPendingWakes, err = b.pg(ctx, "SELECT count(*) FROM harness_thread_state WHERE execution->>'wake_pending' = 'true'"); err != nil {
		backlogErr = errors.Join(backlogErr, err)
	}
	if f.ServerRejected, err = countFileOccurrences(filepath.Join(b.dir, "server.log"), "maximum bytes exceeded"); err != nil {
		backlogErr = errors.Join(backlogErr, err)
	}
	p.RestartRequested = time.Now()
	if err = b.stream.Purge(ctx, jetstream.WithPurgeSubject(turnsFillSubject)); err != nil {
		return errors.Join(pendingErr, probeErr, backlogErr, err)
	}
	if err = resumesStream.Purge(ctx, jetstream.WithPurgeSubject(resumesFillSubject)); err != nil {
		return errors.Join(pendingErr, probeErr, backlogErr, err)
	}
	purged = true
	turnsInfo, err := b.stream.Info(ctx)
	if err != nil {
		return errors.Join(pendingErr, probeErr, backlogErr, err)
	}
	resumesInfo, err := resumesStream.Info(ctx)
	if err != nil {
		return errors.Join(pendingErr, probeErr, backlogErr, err)
	}
	f.TurnsAfterBytes = turnsInfo.State.Bytes
	f.ResumesAfterBytes = resumesInfo.State.Bytes
	p.Restored = time.Now()
	b.sim.log.add("faults", t.ID, fmt.Sprintf("streams purged turns_bytes=%d resumes_bytes=%d server_rejected=%d pg_turns=%d pg_wakes=%d", f.TurnsAfterBytes, f.ResumesAfterBytes, f.ServerRejected, f.PGUnpublishedTurns, f.PGPendingWakes))
	if err = b.restoreWave(ctx, steps); err != nil {
		return errors.Join(pendingErr, probeErr, backlogErr, err)
	}
	b.resumeLoad()
	return errors.Join(pendingErr, probeErr, backlogErr, b.canary(ctx, t, 0))
}
