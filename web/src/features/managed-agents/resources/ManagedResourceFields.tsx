import { useQueries } from '@tanstack/react-query';
import { ChevronDown, Database, FileText, GitBranch, Plus } from 'lucide-react';
import { useMemo } from 'react';

import { anthropicBetaApi } from '@/shared/api/anthropic';
import { useI18n } from '@/shared/i18n';
import { Button } from '@/shared/ui/button';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/shared/ui/dropdown-menu';
import type { EntityOption, ManagedEntityFormValues, MemoryStoreApiResponse } from '../types';
import { SessionFileResourcesField } from '../sessions/SessionFileResourcesField';
import { emptyMemoryAttach, MAX_MEMORY_ATTACHES } from './memory-attach';
import { GitRepositoryFields } from './GitRepositoryFields';
import { emptyGitResource, resourceFormValues } from './git-resource';

type ResourceFieldValues = Pick<
  ManagedEntityFormValues,
  'originalResources' | 'resourcesChanged' | 'fileResources' | 'gitResources' | 'memoryAttaches'
>;

function ExistingResourceList({
  workspaceId,
  resources,
  memoryStores,
}: {
  workspaceId: string;
  resources: ResourceFieldValues['originalResources'];
  memoryStores?: EntityOption[];
}) {
  const knownStoreNames = useMemo(
    () => new Map((memoryStores ?? []).map((option) => [option.id, option.label])),
    [memoryStores],
  );
  const missingStoreIds = useMemo(() => {
    const seen = new Set<string>();
    const ids: string[] = [];
    for (const resource of resources) {
      const storeId = typeof resource.memory_store_id === 'string' ? resource.memory_store_id : '';
      if (!storeId || seen.has(storeId) || knownStoreNames.has(storeId)) continue;
      seen.add(storeId);
      ids.push(storeId);
    }
    return ids;
  }, [resources, knownStoreNames]);

  const storeQueries = useQueries({
    queries: missingStoreIds.map((storeId) => ({
      queryKey: ['memory-store-picker', 'selected', workspaceId, storeId],
      queryFn: () => anthropicBetaApi.memoryStores.retrieve<MemoryStoreApiResponse>(storeId, workspaceId),
      enabled: Boolean(workspaceId && storeId),
      staleTime: 60_000,
      retry: false,
    })),
  });

  const resolvedStoreNames = useMemo(() => {
    const map = new Map(knownStoreNames);
    for (let index = 0; index < missingStoreIds.length; index += 1) {
      const store = storeQueries[index]?.data;
      if (store?.id && store.name) map.set(store.id, store.name);
    }
    return map;
  }, [knownStoreNames, missingStoreIds, storeQueries]);

  return (
    <ul className="space-y-1 text-sm text-muted-foreground">
      {resources.map((resource, index) => {
        const memoryStoreId = typeof resource.memory_store_id === 'string' ? resource.memory_store_id : null;
        const resolvedMemory = memoryStoreId ? (resolvedStoreNames.get(memoryStoreId) ?? memoryStoreId) : null;
        const label = String(
          resource.url ?? resource.mount_path ?? resolvedMemory ?? resource.file_id ?? resource.type,
        );
        return (
          <li key={index} className="break-all">
            {label}
          </li>
        );
      })}
    </ul>
  );
}

export function ManagedResourceFields<T extends ResourceFieldValues>({
  values,
  onChange,
  workspaceId,
  editing = false,
  embedded = false,
  memoryStores,
  allowMemoryStores,
  addButtonVariant = 'outline',
}: {
  values: T;
  onChange: (values: T) => void;
  workspaceId: string;
  editing?: boolean;
  embedded?: boolean;
  memoryStores?: EntityOption[];
  allowMemoryStores?: boolean;
  addButtonVariant?: 'outline' | 'secondary';
}) {
  const { msg } = useI18n();
  const canAttachMemory = allowMemoryStores ?? Boolean(memoryStores);
  const replacingExistingResources = editing && values.originalResources.length > 0;
  const patch = (value: Partial<ResourceFieldValues>) => onChange({ ...values, ...value, resourcesChanged: true });
  return (
    <section className="space-y-3">
      {embedded ? null : (
        <div>
          <h3 className="text-sm font-semibold">{msg('managedAgents.sessions.resources.title', 'Resources')}</h3>
          <p className="mt-1 text-sm text-muted-foreground">
            {msg(
              'managedAgents.git.resourcesHelp',
              'Mount files, Git repositories, or memory stores into the session.',
            )}
          </p>
        </div>
      )}
      {replacingExistingResources && !values.resourcesChanged ? (
        <>
          <ExistingResourceList
            workspaceId={workspaceId}
            resources={values.originalResources}
            memoryStores={memoryStores}
          />
          <Button type="button" variant="outline" size="sm" onClick={() => patch({})}>
            {msg('managedAgents.git.replaceResources', 'Replace resources')}
          </Button>
        </>
      ) : (
        <>
          {replacingExistingResources ? (
            <div className="space-y-2 text-sm text-muted-foreground">
              <p>
                {msg(
                  'managedAgents.git.replaceHelp',
                  'This replaces the entire resource list. Re-enter tokens for private repositories; leave blank for anonymous access.',
                )}
              </p>
              <Button
                type="button"
                variant="link"
                size="sm"
                onClick={() => onChange({ ...values, ...resourceFormValues(values.originalResources) })}
              >
                {msg('managedAgents.git.keepResources', 'Keep existing resources')}
              </Button>
            </div>
          ) : null}
          {values.fileResources.length || values.memoryAttaches.length ? (
            <SessionFileResourcesField
              resources={values.fileResources}
              memoryAttaches={values.memoryAttaches}
              memoryStoreOptions={memoryStores}
              onMemoryAttachesChange={(memoryAttaches) => patch({ memoryAttaches })}
              showAddButton={false}
              showHeading={false}
              workspaceId={workspaceId}
              onChange={(fileResources) => patch({ fileResources })}
            />
          ) : null}
          {values.gitResources.map((resource, index) => (
            <GitRepositoryFields
              key={index}
              resource={resource}
              index={index}
              tokenConfigured={values.originalResources.some(
                (previous) =>
                  previous.type === 'github_repository' &&
                  previous.url === resource.url &&
                  previous.tokenConfigured === true,
              )}
              onChange={(updated) =>
                patch({ gitResources: values.gitResources.map((item, i) => (i === index ? updated : item)) })
              }
              onRemove={() => patch({ gitResources: values.gitResources.filter((_, i) => i !== index) })}
            />
          ))}
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <Button type="button" variant={addButtonVariant} size="sm">
                  <Plus aria-hidden />
                  {msg('managedAgents.sessions.resources.add', 'Add resource')}
                  <ChevronDown aria-hidden />
                </Button>
              }
            />
            <DropdownMenuContent align="start">
              <DropdownMenuItem onClick={() => patch({ gitResources: [...values.gitResources, emptyGitResource()] })}>
                <GitBranch aria-hidden />
                {msg('managedAgents.git.repository', 'Git repository')}
              </DropdownMenuItem>
              <DropdownMenuItem
                onClick={() => patch({ fileResources: [...values.fileResources, { fileId: '', mountPath: '' }] })}
              >
                <FileText aria-hidden />
                {msg('managedAgents.sessions.resources.typeFile', 'File')}
              </DropdownMenuItem>
              {canAttachMemory ? (
                <DropdownMenuItem
                  disabled={values.memoryAttaches.length >= MAX_MEMORY_ATTACHES}
                  onClick={() => patch({ memoryAttaches: [...values.memoryAttaches, emptyMemoryAttach()] })}
                >
                  <Database aria-hidden />
                  {msg('managedAgents.memoryStores.kindTitle', 'Memory store')}
                </DropdownMenuItem>
              ) : null}
            </DropdownMenuContent>
          </DropdownMenu>
        </>
      )}
    </section>
  );
}
