import type { AuthAccount } from '../auth/api';

export function canManageOrganization(account: AuthAccount | null | undefined, organizationUuid: string | undefined) {
  return Boolean(
    organizationUuid &&
    account?.effectiveOrganizationUuid === organizationUuid &&
    account.permissions?.includes('organization:manage'),
  );
}

export function canViewWorkspaces(account: AuthAccount | null | undefined, organizationUuid?: string) {
  return Boolean(
    (!organizationUuid || account?.effectiveOrganizationUuid === organizationUuid) &&
    (account?.permissions?.includes('workspaces:view') || canManageOrganization(account, organizationUuid)),
  );
}

export function canViewOrganization(account: AuthAccount | null | undefined, organizationUuid?: string) {
  return Boolean(
    (!organizationUuid || account?.effectiveOrganizationUuid === organizationUuid) &&
    (account?.permissions?.includes('workspaces:view') ||
      account?.permissions?.includes('members:view') ||
      canManageOrganization(account, organizationUuid)),
  );
}
