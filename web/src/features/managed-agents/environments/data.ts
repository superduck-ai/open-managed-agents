import { useQuery, useQueryClient } from '@tanstack/react-query';
import { consoleResourceListLimit } from '../../../shared/console-list';
import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { consoleApi, getConsoleRequestContext } from '../../../shared/api/client';
import type { EnvironmentApiResponse, PageCursor } from '../types';

export function environmentQueryKey(workspaceId: string) {
  return ['environments', getConsoleRequestContext().organizationUuid, workspaceId] as const;
}

export function useEnvironment(workspaceId: string, id?: string) {
  return useQuery({
    queryKey: [...environmentQueryKey(workspaceId), 'detail', id],
    queryFn: () => anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(id!, workspaceId),
    enabled: Boolean(id),
    retry: false,
  });
}

export function useEnvironments(workspaceId: string, page: PageCursor, search = '', status = 'all') {
  return useQuery({
    queryKey: [...environmentQueryKey(workspaceId), 'list', { page, search, status }],
    queryFn: () =>
      anthropicBetaApi.environments.list<EnvironmentApiResponse>(
        {
          limit: consoleResourceListLimit,
          include_archived: status !== 'active',
          status,
          ...(search ? { search } : {}),
          ...(page ? { page } : {}),
        },
        workspaceId,
      ),
    retry: false,
  });
}

export function useEnvironmentRefresh(workspaceId: string) {
  const client = useQueryClient();
  return (entity?: EnvironmentApiResponse) => {
    if (entity) client.setQueryData([...environmentQueryKey(workspaceId), 'detail', entity.id], entity);
    void client.invalidateQueries({ queryKey: environmentQueryKey(workspaceId) });
  };
}

export type EnvironmentRuntimeLanguage = {
  name: string;
  label?: string;
  category?: 'language' | 'tool';
  default_version?: string;
  allow_custom_version?: boolean;
  versions: Array<{ name: string }>;
};

export type EnvironmentResourceSpec = {
  cpu?: number;
  memory?: number;
  disk?: number;
};

export type EnvironmentResourceOptions = {
  defaults?: EnvironmentResourceSpec;
  limits?: EnvironmentResourceSpec;
};

export type EnvironmentOptions = {
  prebuilds_enabled: boolean;
  terminal_enabled: boolean;
  runtimes: EnvironmentRuntimeLanguage[];
  resources?: EnvironmentResourceOptions;
};

export type TerminalSessionMode = 'template' | 'live';

export type TerminalSessionTicket = {
  ticket: string;
  mode: TerminalSessionMode;
};

export type TerminalSessionStatus = {
  active: boolean;
  attached: boolean;
  mode?: TerminalSessionMode;
  sandbox_id?: string;
  template?: string;
  template_source?: string;
  expires_at?: string;
  detach_expires_at?: string;
  config_changed?: boolean;
};

export function environmentConsolePath(workspaceId: string, path: string) {
  const organization = encodeURIComponent(getConsoleRequestContext().organizationUuid || '');
  return `/api/console/organizations/${organization}/workspaces/${encodeURIComponent(workspaceId)}/environments${path}`;
}

export function createEnvironmentTerminalSession(
  workspaceId: string,
  environmentId: string,
  body: { mode: TerminalSessionMode; fresh?: boolean; draft_config?: Record<string, unknown> },
  signal?: AbortSignal,
) {
  return consoleApi<TerminalSessionTicket>(
    environmentConsolePath(workspaceId, `/${encodeURIComponent(environmentId)}/terminal/sessions`),
    {
      method: 'POST',
      body: JSON.stringify(body),
      signal,
      context: { ...getConsoleRequestContext(), workspaceId },
    },
  );
}

export function stopEnvironmentTerminalSession(workspaceId: string, environmentId: string) {
  return consoleApi<void>(
    environmentConsolePath(workspaceId, `/${encodeURIComponent(environmentId)}/terminal/session`),
    {
      method: 'DELETE',
      context: { ...getConsoleRequestContext(), workspaceId },
    },
  );
}

export function useEnvironmentTerminalSession(workspaceId: string, environmentId?: string, enabled = false) {
  return useQuery({
    queryKey: [...environmentQueryKey(workspaceId), 'terminal-session', environmentId],
    queryFn: ({ signal }) =>
      consoleApi<TerminalSessionStatus>(
        environmentConsolePath(workspaceId, `/${encodeURIComponent(environmentId!)}/terminal/session`),
        {
          signal,
          context: { ...getConsoleRequestContext(), workspaceId },
        },
      ),
    enabled: Boolean(environmentId && enabled),
    staleTime: 0,
    retry: false,
  });
}

export function useEnvironmentOptions(workspaceId: string) {
  return useQuery({
    queryKey: [...environmentQueryKey(workspaceId), 'options'],
    queryFn: ({ signal }) =>
      consoleApi<EnvironmentOptions>(environmentConsolePath(workspaceId, '/options'), {
        signal,
        context: { ...getConsoleRequestContext(), workspaceId },
      }),
    staleTime: 5 * 60_000,
    retry: false,
  });
}
