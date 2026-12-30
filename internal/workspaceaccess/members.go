package workspaceaccess

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
)

func ChangeMember(ctx context.Context, database *db.DB, principal auth.Principal, workspaceID, userID, role, operation string) (db.AdminWorkspaceMember, error) {
	return changeMember(ctx, database, principal, workspaceID, false, userID, role, operation)
}

func ChangeMemberByWorkspaceUUID(ctx context.Context, database *db.DB, principal auth.Principal, workspaceUUID, userID, role, operation string) (db.AdminWorkspaceMember, error) {
	return changeMember(ctx, database, principal, workspaceUUID, true, userID, role, operation)
}

func changeMember(ctx context.Context, database *db.DB, principal auth.Principal, workspaceRef string, byUUID bool, userID, role, operation string) (db.AdminWorkspaceMember, error) {
	var result db.AdminWorkspaceMember
	runTx := database.WithWorkspaceMemberTx
	if byUUID {
		runTx = database.WithWorkspaceMemberTxByUUID
	}
	err := runTx(ctx, principal.OrganizationUUID, principal.UserExternalID, userID, workspaceRef, func(tx *db.WorkspaceMemberTx) error {
		var (
			workspace db.AdminWorkspace
			err       error
		)
		if byUUID {
			workspace, err = tx.GetAdminWorkspaceByUUID(ctx, principal.OrganizationUUID, workspaceRef)
		} else {
			workspace, err = tx.GetAdminWorkspace(ctx, principal.OrganizationUUID, workspaceRef)
		}
		if err != nil {
			return err
		}
		if workspace.ArchivedAt != nil {
			return ErrDenied
		}
		if err := authorizeMemberChange(ctx, tx, principal, workspace); err != nil {
			return err
		}
		if workspace.IsDefault {
			return ErrDefaultProtected
		}
		user, err := tx.GetAdminUser(ctx, principal.OrganizationUUID, userID)
		if err != nil {
			return err
		}
		if err := validateMemberChange(user.Role, role, operation); err != nil {
			return err
		}
		result, err = writeMemberChange(ctx, tx, workspace, user, role, operation)
		return err
	})
	return result, err
}

func authorizeMemberChange(ctx context.Context, tx *db.WorkspaceMemberTx, principal auth.Principal, workspace db.AdminWorkspace) error {
	if principal.UserExternalID == "" && !principal.PlatformOrganizationAdmin(principal.OrganizationUUID) {
		return ErrDenied
	}
	access, err := New(tx).ResolvePrincipalWorkspace(ctx, principal, workspace)
	if err != nil {
		return err
	}
	if !access.ManageMembers() {
		return ErrDenied
	}
	return nil
}

func validateMemberChange(orgRole, role, operation string) error {
	if orgRole == "admin" {
		return ErrInheritedRole
	}
	if _, err := Effective(orgRole, true, ""); err != nil {
		return err
	}
	if operation != "delete" && !Assignable(role) {
		return ErrInvalidRole
	}
	return nil
}

func writeMemberChange(ctx context.Context, tx *db.WorkspaceMemberTx, workspace db.AdminWorkspace, user db.AdminUser, role, operation string) (db.AdminWorkspaceMember, error) {
	member, err := tx.GetAdminWorkspaceMember(ctx, workspace.OrganizationUUID, workspace.UUID, user.UUID)
	found := err == nil
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return member, err
	}
	if operation == "delete" {
		return tx.DeleteMember(ctx, workspace.OrganizationUUID, workspace.ExternalID, user.ExternalID)
	}
	if found {
		if operation == "create" {
			return member, db.ErrDuplicate
		}
		return tx.UpdateMember(ctx, workspace.OrganizationUUID, workspace.ExternalID, user.ExternalID, role)
	}
	if operation == "update" {
		return member, db.ErrNotFound
	}
	externalID, err := ids.New("wmem_")
	if err != nil {
		return member, err
	}
	return tx.InsertMember(ctx, db.AdminWorkspaceMember{
		ExternalID: externalID, OrganizationUUID: workspace.OrganizationUUID, WorkspaceUUID: workspace.UUID,
		WorkspaceExternalID: workspace.ExternalID, UserUUID: user.UUID, UserExternalID: user.ExternalID,
		WorkspaceRole: role, CreatedAt: time.Now().UTC(),
	})
}
