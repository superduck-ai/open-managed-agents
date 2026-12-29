import { replaceEqualDeep, useQuery } from '@tanstack/react-query';
import { useCallback, useEffect, useRef } from 'react';
import type { Dispatch, RefObject, SetStateAction } from 'react';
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
  statusTransitionRef?: RefObject<{ status: string; sequence: number } | null>,
) {
  const fileRefreshInterval = useSessionFileRefreshInterval(session, workspaceId);
  const sessionId = session?.id;
  const archived = Boolean(session?.archived_at);
  const terminal = isTerminalStatus(session?.status);
  const nextFetchMinSequenceRef = useRef<number | undefined>(undefined);
  const { data, error, refetch } = useQuery({
    queryKey: sessionResourcesQueryKey(workspaceId, sessionId),
    queryFn: async ({ signal }) => {
      const minSequence = nextFetchMinSequenceRef.current;
      nextFetchMinSequenceRef.current = undefined;
      const response = await retrieveSessionDetailSession(
        sessionId!,
        workspaceId,
        minSequence !== undefined ? { minSequence } : undefined,
      );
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
    if (openedResources) {
      nextFetchMinSequenceRef.current = undefined;
      void refetch();
    } else if (statusChanged) {
      const transition = statusTransitionRef?.current;
      nextFetchMinSequenceRef.current =
        transition && transition.status === session?.status ? transition.sequence : undefined;
      void refetch();
    }
  }, [refetch, resourcesVisible, session?.status, sessionId, statusTransitionRef, workspaceId]);
  const refresh = useCallback(async () => {
    nextFetchMinSequenceRef.current = undefined;
    await refetch();
  }, [refetch]);
  return {
    refresh,
    error: error ? errorMessage(error) : null,
  };
}
