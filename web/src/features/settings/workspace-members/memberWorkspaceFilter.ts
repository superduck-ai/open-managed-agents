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

export function readWorkspaceFilterFromLocation() {
  if (typeof window === 'undefined') {
    return '';
  }
  const value = new URLSearchParams(window.location.search).get('workspace');
  return value ? value.trim() : '';
}

export function syncWorkspaceFilterInLocation(workspaceId: string) {
  if (typeof window === 'undefined') {
    return;
  }
  const url = new URL(window.location.href);
  if (workspaceId && workspaceId !== 'all') {
    url.searchParams.set('workspace', workspaceId);
  } else {
    url.searchParams.delete('workspace');
  }
  const next = `${url.pathname}${url.search}${url.hash}`;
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
