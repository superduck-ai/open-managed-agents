package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnesssupervisor"
	"golang.org/x/sync/errgroup"
)

const confirmedExit = "confirmed-exit"

func startObservedChild(cmd *exec.Cmd, observe bool) (*harnesssupervisor.Child, error) {
	if !observe {
		return nil, cmd.Start()
	}
	return harnesssupervisor.Start(cmd)
}

func (b *bench) reclaimExited(ctx context.Context, processes []*process, want int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var group errgroup.Group
	for _, p := range processes {
		group.Go(func() error {
			if p.supervisor == nil {
				return errors.New("missing supervisor")
			}
			count, err := p.supervisor.Reclaim(ctx, b.releaseOnce)
			if err != nil {
				return err
			}
			if count != want {
				return fmt.Errorf("worker %s recovered %d claims, expected %d", p.name, count, want)
			}
			return nil
		})
	}
	return group.Wait()
}

func (b *bench) releaseOnce(ctx context.Context, session string, lease db.HarnessTurnLease, hash string) (bool, error) {
	applied, err := b.database.AbandonUnstartedHarnessClaim(ctx, session, lease, hash)
	if err != nil || !applied {
		return false, errors.Join(err, errors.New("missing exit compensation"))
	}
	again, err := b.database.AbandonUnstartedHarnessClaim(ctx, session, lease, hash)
	if again {
		return false, errors.New("duplicate exit compensation")
	}
	return true, err
}
