import type { AuthAccount } from '../auth/api';

export function canManageMembers(account: AuthAccount | null | undefined, orgUuid?: string) {
  return Boolean(
    account?.permissions?.includes('members:manage') && (!orgUuid || account.effectiveOrganizationUuid === orgUuid),
  );
}

export function canViewMembers(account: AuthAccount | null | undefined, orgUuid?: string) {
  return Boolean(
    (!orgUuid || account?.effectiveOrganizationUuid === orgUuid) &&
    (account?.permissions?.includes('members:view') || canManageMembers(account, orgUuid)),
  );
}
