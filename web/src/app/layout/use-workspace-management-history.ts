import { isSettingsPath } from '../../shared/navigation/settings-navigation';
import { normalizeReturnTo } from '../../shared/auth/redirects';
import { quickstartModelSetupReturn } from '../../shared/workspaces/model-setup-navigation';
import { workspaceIdFromPath, workspaceSwitchPath } from '../../shared/workspaces/presentation';

type ManagementOrigin = {
  href: string;
  workspaceId: string;
};

function parseManagementOrigin(value: unknown): ManagementOrigin | null {
  if (!value || typeof value !== 'object') return null;
  const candidate = value as Record<string, unknown>;
  if (typeof candidate.href !== 'string' || typeof candidate.workspaceId !== 'string') return null;
  return { href: candidate.href, workspaceId: candidate.workspaceId };
}

function managementOriginKey(accountId: string | undefined, organizationId: string | undefined) {
  return accountId && organizationId
    ? `oma.workspace-management.return:${JSON.stringify([accountId, organizationId])}`
    : null;
}

export function readWorkspaceManagementOrigin(accountId: string | undefined, organizationId: string | undefined) {
  const key = managementOriginKey(accountId, organizationId);
  try {
    const stored = parseManagementOrigin(JSON.parse(key ? (window.sessionStorage.getItem(key) ?? 'null') : 'null'));
    if (
      stored &&
      normalizeReturnTo(stored.href) === stored.href &&
      !isSettingsPath(new URL(stored.href, window.location.origin).pathname)
    )
      return stored;
  } catch {
    return null;
  }
  return null;
}

export function saveWorkspaceManagementOrigin(
  accountId: string | undefined,
  organizationId: string | undefined,
  origin: ManagementOrigin,
) {
  const key = managementOriginKey(accountId, organizationId);
  if (!key) return;
  try {
    window.sessionStorage.setItem(key, JSON.stringify(origin));
  } catch {
    return;
  }
}

export function initialWorkspaceManagementOrigin(
  accountId: string | undefined,
  organizationId: string | undefined,
  workspaceId: string,
  currentPath: string,
  managementPage: boolean,
) {
  const setupReturn = managementPage ? quickstartModelSetupReturn(window.location.search, workspaceId) : null;
  return setupReturn
    ? { href: setupReturn, workspaceId }
    : (readWorkspaceManagementOrigin(accountId, organizationId) ?? {
        href: managementPage ? '/dashboard' : currentPath,
        workspaceId: workspaceIdFromPath(currentPath) || workspaceId,
      });
}

export function workspaceManagementReturnHref(origin: ManagementOrigin, workspaceId: string) {
  if (origin.workspaceId === workspaceId) return origin.href;
  const url = new URL(origin.href, window.location.origin);
  const search = /^(?:\/quickstart|\/workspaces\/[^/]+\/agent-quickstart)\/?$/.test(url.pathname) ? url.search : '';
  return workspaceSwitchPath(url.pathname, workspaceId) + search + url.hash;
}
