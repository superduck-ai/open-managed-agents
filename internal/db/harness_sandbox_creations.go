package db

import (
	"context"
	"time"

	"github.com/superduck-ai/yourbatis"
)

type HarnessSandboxCreation struct {
	WorkspaceUUID     string
	SandboxUUID       string
	ProvisionUUID     string
	ProviderSandboxID string
}

func (d *DB) RecordHarnessSandboxCreation(ctx context.Context, provision HarnessSandboxProvision, workerUUID, sandboxUUID, providerID string) error {
	if providerID == "" {
		return ErrInvalidState
	}
	return d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		mapper := NewHarnessSandboxProvisionMapper(executor)
		owner, _, active, err := lockActiveProvisionSessionAndCodeSessionTx(ctx, mapper, provision.SessionUUID, provision.CodeSessionUUID)
		if err != nil {
			return err
		}
		if !active {
			return ErrInvalidState
		}
		row, found, err := mapper.LockByUUID(ctx, provision.UUID)
		if err != nil {
			return err
		}
		if !found || row.WorkspaceUUID != provision.WorkspaceUUID || row.SandboxUUID == nil || *row.SandboxUUID != sandboxUUID ||
			!row.ownedBy(provision.SessionUUID, provision.CodeSessionUUID, provision.Generation, provision.Attempt, workerUUID) {
			return ErrInvalidState
		}
		sandboxes := NewEnvironmentSandboxMapper(executor)
		sandbox, found, err := sandboxes.FindByUUID(ctx, row.WorkspaceUUID, sandboxUUID)
		if err != nil {
			return err
		}
		if !found || sandbox.State != "creating" || !matchesCreationOwner(sandbox, owner, providerID) || !matchesProvisionSandbox(sandbox, row) {
			return ErrInvalidState
		}
		return sandboxes.UpdateState(ctx, environmentSandboxStateParams{
			WorkspaceUUID: row.WorkspaceUUID, ExternalID: sandbox.ExternalID, State: "creating", ProviderSandboxID: &providerID,
		})
	})
}

func matchesCreationOwner(s environmentSandboxMapperRow, owner harnessProvisionSessionRow, providerID string) bool {
	return s.SessionUUID != nil && *s.SessionUUID == owner.UUID && s.OrganizationUUID == owner.OrganizationUUID && s.WorkspaceUUID == owner.WorkspaceUUID &&
		s.CodeSessionUUID != nil && s.Provider == "e2b" && s.WorkUUID == nil && (s.ProviderSandboxID == nil || *s.ProviderSandboxID == providerID)
}

func matchesProvisionSandbox(s environmentSandboxMapperRow, p harnessSandboxProvisionRow) bool {
	return s.OrganizationUUID == p.OrganizationUUID && s.WorkspaceUUID == p.WorkspaceUUID && s.SessionUUID != nil && *s.SessionUUID == p.SessionUUID &&
		s.CodeSessionUUID != nil && *s.CodeSessionUUID == p.CodeSessionUUID
}

func (d *DB) RetireOrphanedHarnessSandbox(ctx context.Context, creation HarnessSandboxCreation) (bool, error) {
	if creation.ProviderSandboxID == "" {
		return false, nil
	}
	sandbox, found, err := NewEnvironmentSandboxMapper(d.mapperDB).FindByUUID(ctx, creation.WorkspaceUUID, creation.SandboxUUID)
	if err != nil || !found || sandbox.SessionUUID == nil || sandbox.CodeSessionUUID == nil || (sandbox.State != "creating" && sandbox.State != "failed") {
		return false, err
	}
	var retired bool
	err = d.mapperDB.Transaction(ctx, func(executor yourbatis.Executor) error {
		sandboxes := NewEnvironmentSandboxMapper(executor)
		mapper := NewHarnessSandboxProvisionMapper(executor)
		owner, ok, err := mapper.LockSessionByUUID(ctx, *sandbox.SessionUUID)
		if err != nil || !ok || owner.WorkspaceUUID != sandbox.WorkspaceUUID || owner.OrganizationUUID != sandbox.OrganizationUUID {
			return err
		}
		provision, ok, err := mapper.LockByUUID(ctx, creation.ProvisionUUID)
		if err != nil {
			return err
		}
		removed := owner.DeletedAt != nil || owner.ArchivedAt != nil
		if !ok && !removed {
			return nil
		}
		current, ok, err := sandboxes.FindByUUID(ctx, creation.WorkspaceUUID, creation.SandboxUUID)
		if err != nil || !ok {
			return err
		}
		if !matchesCreationOwner(current, owner, creation.ProviderSandboxID) || (!removed && !matchesProvisionSandbox(current, provision)) {
			return nil
		}
		if current.State == "failed" {
			retired = true
			return nil
		}
		if current.State != "creating" || (!removed && !abandonedProvision(provision, current.UUID)) {
			return nil
		}
		rows, err := sandboxes.RetireCreatingByUUID(ctx, current.WorkspaceUUID, current.UUID, "abandoned sandbox creation", time.Now().UTC())
		retired = rows == 1
		return err
	})
	return retired && err == nil, err
}

func abandonedProvision(p harnessSandboxProvisionRow, sandboxUUID string) bool {
	return p.SandboxUUID != nil && *p.SandboxUUID == sandboxUUID && (p.State == HarnessSandboxProvisionQueued || p.State == HarnessSandboxProvisionFailed || p.State == HarnessSandboxProvisionCancelled)
}
