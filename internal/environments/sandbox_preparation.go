package environments

import (
	"context"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const sandboxPreparationMaxAge = 3 * time.Minute

func (r *Runner) startSandboxPreparation(ctx context.Context, record db.EnvironmentSandbox, work db.EnvironmentWork, providerID string, reusedFromPool bool) (context.Context, func(), error) {
	alreadyBound := reusedFromPool || (record.PoolEntryUUID != nil && *record.PoolEntryUUID != "")
	if !alreadyBound {
		if err := r.db.UpdateEnvironmentSandboxState(ctx, record.WorkspaceUUID, record.ExternalID, "creating", &providerID, nil, nil); err != nil {
			return nil, nil, err
		}
	}
	acquiredAt := time.Now()
	leaseAnchor := record.CreatedAt
	if alreadyBound || leaseAnchor.IsZero() {
		leaseAnchor = acquiredAt
	}
	preparationDeadline := leaseAnchor.Add(sandboxPreparationMaxAge)
	preparationCtx, cancelPreparation := context.WithDeadline(ctx, preparationDeadline)
	ttl := r.sandboxTimeout()
	leaseStarted := false
	leaseCtx, stopLease, err := keepSandboxPreparationLeaseWithMode(preparationCtx, ttl, alreadyBound, func(renewCtx context.Context) error {
		if err := r.checkSandboxPreparation(renewCtx, record, work, providerID); err != nil {
			return err
		}
		if !leaseStarted {
			leaseStarted = true
			if time.Since(leaseAnchor) < ttl/3 {
				return nil
			}
		}
		return r.provider.SetTimeout(renewCtx, providerID, ttl)
	})
	if err != nil {
		cancelPreparation()
		return nil, nil, err
	}
	return leaseCtx, func() { stopLease(); cancelPreparation() }, nil
}

func (r *Runner) checkSandboxPreparation(ctx context.Context, record db.EnvironmentSandbox, work db.EnvironmentWork, providerID string) error {
	current, err := r.db.GetEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
	if err != nil {
		return err
	}
	if current.UUID != work.UUID || (current.State != "starting" && current.State != "active") {
		return db.ErrInvalidState
	}
	session, found, err := r.db.GetSessionByUUID(ctx, work.WorkspaceUUID, work.SessionUUID)
	if err != nil {
		return err
	}
	if !found || session.OrganizationUUID != work.OrganizationUUID || session.ArchivedAt != nil || session.DeletedAt != nil || session.Status == "terminated" {
		return db.ErrInvalidState
	}
	sandbox, found, err := r.db.GetPendingEnvironmentSandboxForWork(ctx, work)
	if err != nil {
		return err
	}
	if !found || sandbox.UUID != record.UUID || (sandbox.State != "creating" && sandbox.State != "running") || sandbox.ProviderSandboxID == nil || *sandbox.ProviderSandboxID != providerID {
		return db.ErrInvalidState
	}
	return nil
}

func keepSandboxPreparationLease(ctx context.Context, ttl time.Duration, renew func(context.Context) error) (context.Context, func(), error) {
	return keepSandboxPreparationLeaseWithMode(ctx, ttl, false, renew)
}

func keepSandboxPreparationLeaseWithMode(ctx context.Context, ttl time.Duration, skipInitial bool, renew func(context.Context) error) (context.Context, func(), error) {
	interval := max(ttl/3, time.Nanosecond)
	leaseCtx, cancel := context.WithCancelCause(ctx)
	refresh := func() error {
		if err := leaseCtx.Err(); err != nil {
			return err
		}
		requestCtx, finish := context.WithTimeout(leaseCtx, interval)
		defer finish()
		return renew(requestCtx)
	}
	if !skipInitial {
		if err := refresh(); err != nil {
			cancel(err)
			return nil, nil, fmt.Errorf("renew sandbox preparation lease: %w", err)
		}
	} else if err := leaseCtx.Err(); err != nil {
		cancel(err)
		return nil, nil, fmt.Errorf("renew sandbox preparation lease: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-ticker.C:
				if err := refresh(); err != nil {
					cancel(fmt.Errorf("renew sandbox preparation lease: %w", err))
					return
				}
			}
		}
	}()
	return leaseCtx, func() { cancel(nil); <-done }, nil
}

func sandboxPreparationBackgroundContext(parent, preparation context.Context) (context.Context, func(bool) error) {
	runtimeCtx, cancel := context.WithCancelCause(parent)
	stopPropagation := context.AfterFunc(preparation, func() { cancel(context.Cause(preparation)) })
	finished := false
	return runtimeCtx, func(success bool) error {
		if finished {
			return nil
		}
		finished = true
		detached := stopPropagation()
		if !success || !detached || preparation.Err() != nil {
			cancel(context.Cause(preparation))
		}
		return context.Cause(runtimeCtx)
	}
}

func (r *Runner) finishSandboxPreparation(finishBackground func(bool) error, work db.EnvironmentWork, preparation *managedAgentLaunchPreparation, launch *managedAgentRuntimeLaunch, failSandbox func(error)) error {
	err := finishBackground(true)
	if err != nil {
		if preparation != nil && launch != nil {
			r.terminateFailedManagedAgentRuntime(work, preparation.Session, *launch, err)
		}
		failSandbox(err)
	}
	return err
}
