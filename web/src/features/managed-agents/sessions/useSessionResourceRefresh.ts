import { replaceEqualDeep, useQuery } from '@tanstack/react-query';
import { useCallback, useEffect, useRef } from 'react';
import type { Dispatch, SetStateAction } from 'react';
import { retrieveSessionDetailSession } from '../api';
import type { SessionApiResponse } from '../types';
import { errorMessage } from '../utils';
import { useSessionFileRefreshInterval } from './useSessionFileRefreshInterval';

export function sessionResourcesQueryKey(workspaceId: string, sessionId: string | undefined) {
  return ['session-resources', workspaceId, sessionId] as const;
}

function isTerminalStatus(status: string | undefined) {
  const normalized = status?.toLowerCase();
  return normalized === 'terminated' || normalized === 'deleted';
}

export function useSessionResourceRefresh(
  session: SessionApiResponse | null,
  workspaceId: string,
  resourcesVisible: boolean,
  setSession: Dispatch<SetStateAction<SessionApiResponse | null>>,
) {
  const fileRefreshInterval = useSessionFileRefreshInterval(session, workspaceId);
  const sessionId = session?.id;
  const archived = Boolean(session?.archived_at);
  const terminal = isTerminalStatus(session?.status);
  const { data, error, refetch } = useQuery({
    queryKey: sessionResourcesQueryKey(workspaceId, sessionId),
    queryFn: async ({ signal }) => {
      const response = await retrieveSessionDetailSession(sessionId!, workspaceId);
      signal.throwIfAborted();
      return response;
    },
    select: (response) => response.resources,
    enabled: Boolean(sessionId),
    staleTime: 5_000,
    refetchInterval: () => {
      if (typeof document !== 'undefined' && document.hidden) return false;
      if (fileRefreshInterval) return fileRefreshInterval;
      if (resourcesVisible && !archived && !terminal) return 10_000;
      return false;
    },
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: true,
    retry: false,
  });
  useEffect(() => {
    if (data)
      setSession((current) => {
        if (!current || current.id !== sessionId) return current;
        const resources = replaceEqualDeep(current.resources, data);
        return resources === current.resources ? current : { ...current, resources };
      });
  }, [data, sessionId, setSession, workspaceId]);
  const previousRef = useRef<{
    workspaceId: string;
    sessionId: string | undefined;
    resourcesVisible: boolean;
    status: string | undefined;
  } | null>(null);
  useEffect(() => {
    const previous = previousRef.current;
    previousRef.current = {
      workspaceId,
      sessionId,
      resourcesVisible,
      status: session?.status,
    };
    if (!sessionId || !previous || previous.sessionId !== sessionId || previous.workspaceId !== workspaceId) {
      return;
    }
    const openedResources = !previous.resourcesVisible && resourcesVisible;
    const statusChanged = previous.status !== session?.status;
    if (openedResources || statusChanged) {
      void refetch();
    }
  }, [refetch, resourcesVisible, session?.status, sessionId, workspaceId]);
  const refresh = useCallback(async () => {
    await refetch();
  }, [refetch]);
  return {
    refresh,
    error: error ? errorMessage(error) : null,
  };
}
