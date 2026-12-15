import type { Workspace } from '../../../shared/workspaces/api';

export type WorkspaceFilterState =
  | { kind: 'all' }
  | { kind: 'loading' }
  | { kind: 'workspace'; workspace: Workspace }
  | { kind: 'default_notice' }
  | { kind: 'unavailable'; requestedId: string };

export function workspaceFilterId(workspace: Pick<Workspace, 'id' | 'external_id'>) {
  return workspace.external_id || workspace.id;
}

export function nonDefaultActiveWorkspaces(workspaces: Workspace[]) {
  return workspaces.filter((workspace) => !workspace.is_default && !workspace.archived_at);
}

export function readWorkspaceFilterFromSearch(search: string) {
  const value = new URLSearchParams(search).get('workspace');
  return value ? value.trim() : '';
}

export function readWorkspaceFilterFromLocation() {
  if (typeof window === 'undefined') {
    return '';
  }
  return readWorkspaceFilterFromSearch(window.location.search);
}

export function buildWorkspaceFilterHref(pathname: string, search: string, hash: string, workspaceId: string) {
  const params = new URLSearchParams(search);
  if (workspaceId && workspaceId !== 'all') {
    params.set('workspace', workspaceId);
  } else {
    params.delete('workspace');
  }
  const query = params.toString();
  const normalizedHash = hash ? (hash.startsWith('#') ? hash : `#${hash}`) : '';
  return `${pathname}${query ? `?${query}` : ''}${normalizedHash}`;
}

export function syncWorkspaceFilterInLocation(workspaceId: string) {
  if (typeof window === 'undefined') {
    return;
  }
  const next = buildWorkspaceFilterHref(
    window.location.pathname,
    window.location.search,
    window.location.hash,
    workspaceId,
  );
  const current = `${window.location.pathname}${window.location.search}${window.location.hash}`;
  if (next !== current) {
    window.history.replaceState(window.history.state, '', next);
  }
}

export function resolveWorkspaceFilter(
  requestedId: string,
  workspaces: Workspace[],
  isLoading: boolean,
): WorkspaceFilterState {
  if (!requestedId || requestedId === 'all') {
    return { kind: 'all' };
  }
  if (requestedId.toLowerCase() === 'default') {
    return { kind: 'default_notice' };
  }
  const matched = workspaces.find((workspace) => workspace.id === requestedId || workspace.external_id === requestedId);
  if (matched?.is_default) {
    return { kind: 'default_notice' };
  }
  if (matched && !matched.archived_at) {
    return { kind: 'workspace', workspace: matched };
  }
  if (isLoading) {
    return { kind: 'loading' };
  }
  return { kind: 'unavailable', requestedId };
}
