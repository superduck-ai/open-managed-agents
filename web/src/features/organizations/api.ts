import type { I18nContextValue } from '../../shared/i18n/context';
import { consoleApi, type ApiError } from '../../shared/api/client';
import { normalizeReturnTo } from '../../shared/auth/redirects';
import type { OrganizationPickerItem } from './organizationPicker';

export function invitationReturnTo(value?: string) {
  const target = normalizeReturnTo(value);
  return target.split(/[?#]/)[0].replace(/\/$/, '') === '/invites' ? '/' : target;
}

const organizationRoleLabels: Record<string, string> = {
  admin: '管理员',
  user: '用户',
};

export function organizationRoleLabel(role?: string, msg?: I18nContextValue['msg']) {
  const fallback = organizationRoleLabels[role ?? ''] ?? '成员';
  const id =
    role === 'admin'
      ? 'account.role.workspace_admin'
      : role === 'user'
        ? 'account.role.workspace_user'
        : 'members.role.member';
  return msg?.(id, fallback) ?? fallback;
}

export function organizationAccessLabel(
  item: Pick<OrganizationPickerItem, 'access' | 'role'>,
  msg?: I18nContextValue['msg'],
) {
  if (item.access === 'platform_admin') {
    return msg?.('organizations.platformAccess', 'Platform access') ?? '平台访问';
  }
  return organizationRoleLabel(item.role, msg);
}

export function isPlatformSearchDeniedError(error: unknown): boolean {
  const apiError = error as Partial<ApiError> | null;
  return (
    apiError?.status === 403 &&
    (apiError.code === 'platform_access_denied' || apiError.code === 'verified_login_required')
  );
}

export function platformSwitchErrorMessage(error: unknown, msg?: I18nContextValue['msg']): string {
  const text = (id: string, value: string) => msg?.(id, value) ?? value;
  const apiError = error as Partial<ApiError> | null;
  if (apiError?.status === 403) {
    if (apiError.code === 'verified_login_required') {
      return text(
        'organizations.switchError.verifiedLogin',
        'Sign in again with an email verification code to switch to this organization.',
      );
    }
    return text(
      'organizations.switchError.forbidden',
      'You do not have permission to enter this organization, or your super administrator access has changed.',
    );
  }
  if (apiError?.status === 404) {
    return text('organizations.switchError.notFound', 'The target organization does not exist or is unavailable.');
  }
  return text('organizations.switchError.generic', 'Could not switch organization. Please try again.');
}

export function platformSearchErrorMessage(
  error: unknown,
  msg?: I18nContextValue['msg'],
): { message: string; retryable: boolean } {
  const text = (id: string, value: string) => msg?.(id, value) ?? value;
  const apiError = error as Partial<ApiError> | null;
  if (apiError?.status === 403 && apiError.code === 'verified_login_required') {
    return {
      message: text(
        'organizations.searchError.verifiedLogin',
        'Sign in again with an email verification code to search all organizations.',
      ),
      retryable: false,
    };
  }
  if (apiError?.status === 403 && apiError.code === 'platform_access_denied') {
    return {
      message: text(
        'organizations.searchError.denied',
        'Super administrator access is required to search all organizations. You can still switch between your member organizations.',
      ),
      retryable: false,
    };
  }
  return {
    message: text(
      'organizations.searchError.failed',
      'Could not load all organizations. You can retry or switch between your member organizations.',
    ),
    retryable: true,
  };
}

export function invitationErrorMessage(error: unknown, fallback?: string, msg?: I18nContextValue['msg']) {
  const text = (id: string, value: string) => msg?.(id, value) ?? value;
  const apiError = error as Partial<ApiError> | null;
  switch (apiError?.status) {
    case 401:
      return text('invitations.error.sessionExpired', '登录已失效，请重新登录。');
    case 403:
      return text('invitations.error.forbidden', '你无权处理此邀请。');
    case 404:
      return text('invitations.error.unavailable', '此邀请不存在或已不可用。');
    case 409:
      if (apiError.message === 'Invitation has expired')
        return text('invitations.error.expired', '此邀请已过期，请联系组织管理员重新邀请。');
      if (apiError.message === 'Invitation has been revoked')
        return text('invitations.error.revoked', '此邀请已被撤销，请联系组织管理员。');
      if (apiError.message === 'Invitation can no longer be processed')
        return text('invitations.error.processed', '此邀请已处理，无需重复操作。');
      return text('invitations.error.changed', '此邀请状态已变更，请刷新后重试。');
    default:
      return fallback ?? text('invitations.error.generic', '操作失败，请重试。');
  }
}

export class InvitationSwitchError extends Error {}

export type Invitation = {
  id: string;
  organization_uuid: string;
  organization_name: string;
  role: string;
  invited_at: string;
  expires_at: string;
};

export function listInvitations() {
  return consoleApi<{ data: Invitation[] }>('/api/invitations', { context: {} });
}

export function respondToInvitation(id: string, action: 'accept' | 'decline') {
  return consoleApi<{ id: string; status: string; organization_uuid: string }>(
    `/api/invitations/${encodeURIComponent(id)}/${action}`,
    { method: 'POST', context: {} },
  );
}
