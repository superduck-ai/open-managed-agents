import { useQueries, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useRef } from 'react';
import { listSessionFiles, retrieveFileMetadata } from '../api';
import type { FileMetadataApiResponse, SessionApiResponse, SessionResourceApiResponse } from '../types';
import { useSessionFileRefreshInterval } from './useSessionFileRefreshInterval';

export type SessionFileSummary = { name: string; size: number; downloadable?: boolean };

export function sessionFilesQueryKey(workspaceId: string, sessionId: string) {
  return ['files', workspaceId, 'session', sessionId] as const;
}

function sessionFileMetadataQueryKey(workspaceId: string, resource: SessionResourceApiResponse) {
  return ['files', workspaceId, 'metadata', resource.file_id, resource.updated_at ?? ''] as const;
}

export function useSessionFileMetadata(session: SessionApiResponse, workspaceId: string, enabled = true) {
  const resources = enabled
    ? [
        ...new Map(
          session.resources.filter((resource) => resource.file_id).map((resource) => [resource.file_id!, resource]),
        ).values(),
      ]
    : [];
  const queries = useQueries({
    queries: resources.map((resource) => ({
      queryKey: sessionFileMetadataQueryKey(workspaceId, resource),
      queryFn: () => retrieveFileMetadata(resource.file_id!, workspaceId),
      staleTime: 15000,
      retry: false,
    })),
  });
  return Object.fromEntries(
    queries.flatMap(({ data }) =>
      data
        ? [
            [
              data.id,
              {
                name: data.filename,
                size: data.size_bytes,
                downloadable: data.downloadable,
              },
            ],
          ]
        : [],
    ),
  ) as Record<string, SessionFileSummary>;
}

export function sessionOutputFiles(files: FileMetadataApiResponse[]) {
  return [...new Map(files.filter((file) => file.downloadable === true).map((file) => [file.id, file])).values()].sort(
    (left, right) => Date.parse(right.created_at) - Date.parse(left.created_at),
  );
}

export function useSessionOutputFiles(session: SessionApiResponse, workspaceId: string, refreshKey: number) {
  const queryClient = useQueryClient();
  const refetchInterval = useSessionFileRefreshInterval(session, workspaceId);
  const query = useQuery({
    queryKey: sessionFilesQueryKey(workspaceId, session.id),
    queryFn: ({ signal }) => listSessionFiles(session.id, workspaceId, signal),
    refetchInterval,
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: true,
    retry: false,
  });
  const { data, refetch } = query;
  const signature = session.resources
    .map((resource) => `${resource.file_id ?? ''}:${resource.updated_at ?? ''}`)
    .join('|');
  const triggerKey = `${workspaceId}\0${session.id}\0${refreshKey}\0${session.status}\0${session.archived_at ?? ''}\0${signature}`;
  const previousTriggerRef = useRef(triggerKey);
  useEffect(() => {
    if (previousTriggerRef.current === triggerKey) {
      return;
    }
    previousTriggerRef.current = triggerKey;
    void refetch();
  }, [refetch, triggerKey]);
  useEffect(() => {
    if (!data) return;
    const filesById = new Map(data.data.map((file) => [file.id, file]));
    for (const resource of session.resources) {
      const file = filesById.get(resource.file_id ?? '');
      if (file) queryClient.setQueryData(sessionFileMetadataQueryKey(workspaceId, resource), file);
    }
  }, [data, queryClient, session.resources, workspaceId]);
  const files = useMemo(() => sessionOutputFiles(data?.data ?? []), [data]);
  return { files, error: query.error, refresh: refetch };
}
