import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { retrieveManagedEntity } from '../api';
import type { EnvironmentApiResponse, PageCursor, PageResponse } from '../types';

export const environmentPickerPageLimit = 20;

export function listEnvironmentPickerPage(workspaceId: string, search: string, page?: PageCursor) {
  return anthropicBetaApi.environments.list<EnvironmentApiResponse>(
    {
      limit: environmentPickerPageLimit,
      include_archived: false,
      ...(search ? { search } : {}),
      ...(page ? { page } : {}),
    },
    workspaceId,
  ) as Promise<PageResponse<EnvironmentApiResponse>>;
}

export function retrieveEnvironmentOption(workspaceId: string, environmentId: string) {
  return retrieveManagedEntity('environments', environmentId, workspaceId) as Promise<EnvironmentApiResponse>;
}

export function dedupeEnvironmentOptions(environments: EnvironmentApiResponse[]) {
  const seen = new Set<string>();
  return environments.filter((environment) => {
    if (seen.has(environment.id)) return false;
    seen.add(environment.id);
    return true;
  });
}
