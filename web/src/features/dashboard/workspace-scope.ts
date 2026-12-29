import { useLocation } from '@tanstack/react-router';
import type { useI18n } from '../../shared/i18n';
import { useWorkspace } from '../../shared/workspaces/context';
import { workspaceIdFromPath } from '../../shared/workspaces/presentation';

export function useDashboardWorkspaceScope() {
  const { activeWorkspace, activeWorkspaceId, workspaces } = useWorkspace();
  const pathname = useLocation({ select: (location) => location.pathname });
  const routeWorkspaceId = workspaceIdFromPath(pathname);
  const workspaceId = routeWorkspaceId || activeWorkspaceId;
  const routeWorkspace = workspaces.find((workspace) => workspace.id === workspaceId);
  return {
    workspaceId,
    workspaceName:
      routeWorkspace?.name || (workspaceId === activeWorkspaceId ? activeWorkspace.name : workspaceId || 'current'),
  };
}

export function currentSkillId() {
  const querySkill = new URLSearchParams(window.location.search).get('skill');
  if (querySkill) {
    return querySkill;
  }
  const match = window.location.pathname.match(/\/skills\/([^/?#]+)/);
  if (!match || match[1] === 'new') {
    return '';
  }
  return decodeURIComponent(match[1]);
}

export function formatRole(role?: string, msg?: ReturnType<typeof useI18n>['msg']) {
  if (!role) {
    return msg ? msg('members.role.member', 'Member') : 'Member';
  }
  return role
    .split(/[_\s-]+/)
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1).toLowerCase())
    .join(' ');
}

export function titleize(section: string) {
  return section
    .split('-')
    .filter(Boolean)
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(' ');
}
