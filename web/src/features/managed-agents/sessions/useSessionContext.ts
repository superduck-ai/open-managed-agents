import { useQuery } from '@tanstack/react-query';
import { consoleApi } from '@/shared/api/client';
import { useWorkspace } from '@/shared/workspaces/context';
import type { QuickstartSessionEvent, SessionApiResponse } from '../types';
import { sessionStatusIsLive } from './sessionDetailModel';
import { sessionComposerModel, type ContextReading } from './sessionUsage';

export function sessionContextQueryKey(orgUuid: string, workspaceId: string, sessionId: string) {
  return ['console', 'session-context', orgUuid, workspaceId, sessionId] as const;
}

export function useSessionContext(
  session: Pick<SessionApiResponse, 'id' | 'agent' | 'status'> | null,
  events: QuickstartSessionEvent[] | undefined,
  mainLane: boolean,
) {
  const { orgUuid = '', activeWorkspaceId } = useWorkspace();
  const model = mainLane ? sessionComposerModel(session?.agent, events ?? []) : '';
  const sessionId = session?.id ?? '';
  const enabled = Boolean(mainLane && orgUuid && activeWorkspaceId && sessionId);
  const scope = sessionContextQueryKey(orgUuid, activeWorkspaceId, sessionId);
  const query = useQuery<ContextReading | null>({
    queryKey: [...scope, session?.status],
    placeholderData: (previous, query) =>
      scope.every((key, index) => query?.queryKey[index] === key) ? previous : undefined,
    queryFn: ({ signal }) =>
      consoleApi<ContextReading | null>(
        `/api/console/organizations/${encodeURIComponent(orgUuid)}/workspaces/${encodeURIComponent(activeWorkspaceId)}/sessions/${encodeURIComponent(sessionId)}/context`,
        { signal },
      ),
    enabled,
    refetchInterval: () => {
      if (typeof document !== 'undefined' && document.hidden) return false;
      return session && sessionStatusIsLive(session.status) ? 5000 : false;
    },
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: true,
    gcTime: 0,
    retry: false,
  });
  return { model, context: enabled && query.isSuccess ? query.data : null };
}
