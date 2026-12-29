import { ChevronDown, Database, FileText, Plus, Trash2 } from 'lucide-react';
import { type InfiniteData, useInfiniteQuery, useQueries, useQueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useRef, useState } from 'react';
import { useI18n } from '@/shared/i18n';
import { cn } from '@/shared/lib/utils';
import { Button, ButtonLink } from '@/shared/ui/button';
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/shared/ui/card';
import {
  Combobox,
  ComboboxContent,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxList,
} from '@/shared/ui/combobox';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/shared/ui/dropdown-menu';
import { Field, FieldDescription, FieldLabel } from '@/shared/ui/field';
import { InputGroup, InputGroupAddon, InputGroupInput, InputGroupText } from '@/shared/ui/input-group';
import { listSessionFileOptions, retrieveFileMetadata } from '../api';
import { MANAGED_LIST_STALE_TIME_MS, sessionFileOptionsQueryKey } from '../query-keys';
import { MemoryStoreResourceCards } from '../resources/MemoryStoresAttachField';
import { emptyMemoryAttach, MAX_MEMORY_ATTACHES } from '../resources/memory-attach';
import type {
  EntityOption,
  FileMetadataApiResponse,
  MemoryAttachFormValue,
  SessionFileResourceFormValue,
} from '../types';
import { formatBytes } from '../utils';
import { hasSessionFileMountPath, isValidSessionFileMountPath, SESSION_FILE_UPLOADS_ROOT } from './file-resource-path';

export { areSessionFileResourcesValid } from './file-resource-form';

type SessionFileOptionsPage = Awaited<ReturnType<typeof listSessionFileOptions>>;

function mergeRefreshedFirstFilePage(
  current: InfiniteData<SessionFileOptionsPage, string | null> | undefined,
  freshFirstPage: SessionFileOptionsPage,
): InfiniteData<SessionFileOptionsPage, string | null> {
  if (!current?.pages.length) {
    return { pages: [freshFirstPage], pageParams: [null] };
  }
  const currentFirst = current.pages[0];
  const currentData = currentFirst.data ?? [];
  const nextData = freshFirstPage.data ?? [];
  const unchanged =
    currentData.length === nextData.length &&
    currentData.every((file, index) => file.id === nextData[index]?.id) &&
    currentFirst.has_more === freshFirstPage.has_more &&
    currentFirst.last_id === freshFirstPage.last_id;
  if (unchanged) {
    return {
      ...current,
      pages: [freshFirstPage, ...current.pages.slice(1)],
    };
  }
  return { pages: [freshFirstPage], pageParams: [null] };
}

export function SessionFileResourcesField({
  resources,
  showAddButton = true,
  showHeading = true,
  variant = 'cards',
  workspaceId,
  onChange,
  memoryAttaches = [],
  memoryStoreOptions = [],
  onMemoryAttachesChange,
}: {
  resources: SessionFileResourceFormValue[];
  showAddButton?: boolean;
  showHeading?: boolean;
  variant?: 'cards' | 'plain';
  workspaceId: string;
  onChange?: (resources: SessionFileResourceFormValue[]) => void;
  memoryAttaches?: MemoryAttachFormValue[];
  memoryStoreOptions?: EntityOption[];
  onMemoryAttachesChange?: (attaches: MemoryAttachFormValue[]) => void;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const refreshingFirstPageRef = useRef(false);
  const refreshAbortRef = useRef<AbortController | null>(null);
  const [refreshingFirstPage, setRefreshingFirstPage] = useState(false);
  const includeFiles = Boolean(onChange);
  const filesQueryKey = useMemo(() => sessionFileOptionsQueryKey(workspaceId), [workspaceId]);

  useEffect(() => {
    return () => {
      refreshAbortRef.current?.abort();
      refreshAbortRef.current = null;
      refreshingFirstPageRef.current = false;
    };
  }, [workspaceId]);
  const filesQuery = useInfiniteQuery({
    queryKey: filesQueryKey,
    queryFn: ({ pageParam, signal }) =>
      listSessionFileOptions(workspaceId, { afterId: pageParam ?? undefined, signal }),
    initialPageParam: null as string | null,
    getNextPageParam: (lastPage) => (lastPage.has_more && lastPage.last_id ? lastPage.last_id : undefined),
    enabled: includeFiles && resources.length > 0 && Boolean(workspaceId),
    staleTime: MANAGED_LIST_STALE_TIME_MS,
    retry: false,
  });
  const refreshFirstFilePage = async () => {
    if (!workspaceId || filesQuery.isPending || refreshingFirstPageRef.current) {
      return;
    }
    if (filesQuery.isError && !filesQuery.data?.pages.length) {
      void filesQuery.refetch();
      return;
    }
    const controller = new AbortController();
    refreshAbortRef.current = controller;
    refreshingFirstPageRef.current = true;
    setRefreshingFirstPage(true);
    try {
      await queryClient.cancelQueries({ queryKey: filesQueryKey });
      if (controller.signal.aborted) {
        return;
      }
      const freshFirstPage = await listSessionFileOptions(workspaceId, {
        afterId: undefined,
        signal: controller.signal,
      });
      if (controller.signal.aborted) {
        return;
      }
      queryClient.setQueryData<InfiniteData<SessionFileOptionsPage, string | null>>(filesQueryKey, (current) =>
        mergeRefreshedFirstFilePage(current, freshFirstPage),
      );
    } catch {
      return;
    } finally {
      if (refreshAbortRef.current === controller) {
        refreshAbortRef.current = null;
        refreshingFirstPageRef.current = false;
        setRefreshingFirstPage(false);
      }
    }
  };
  const loadedFiles = useMemo(() => {
    const seen = new Set<string>();
    const items: FileMetadataApiResponse[] = [];
    for (const page of filesQuery.data?.pages ?? []) {
      for (const file of page.data ?? []) {
        if (!seen.has(file.id)) {
          seen.add(file.id);
          items.push(file);
        }
      }
    }
    return items;
  }, [filesQuery.data]);
  const missingSelectedIds = useMemo(() => {
    const loadedIds = new Set(loadedFiles.map((file) => file.id));
    return [...new Set(resources.map((resource) => resource.fileId).filter((id) => id && !loadedIds.has(id)))];
  }, [loadedFiles, resources]);
  const selectedFileQueries = useQueries({
    queries: missingSelectedIds.map((fileId) => ({
      queryKey: ['managed-agents', 'session-file-option', workspaceId, fileId],
      queryFn: () => retrieveFileMetadata(fileId, workspaceId),
      enabled: includeFiles && Boolean(workspaceId),
      staleTime: MANAGED_LIST_STALE_TIME_MS,
      retry: false,
    })),
  });
  const files = useMemo(() => {
    const extra = selectedFileQueries
      .map((query) => query.data)
      .filter((item): item is FileMetadataApiResponse => Boolean(item));
    if (!extra.length) {
      return loadedFiles;
    }
    const seen = new Set(loadedFiles.map((file) => file.id));
    return [...loadedFiles, ...extra.filter((file) => !seen.has(file.id))];
  }, [loadedFiles, selectedFileQueries]);
  const updateResource = (index: number, patch: Partial<SessionFileResourceFormValue>) => {
    onChange?.(
      resources.map((resource, resourceIndex) => (resourceIndex === index ? { ...resource, ...patch } : resource)),
    );
  };
  const removeResource = (index: number) => {
    onChange?.(resources.filter((_, resourceIndex) => resourceIndex !== index));
  };

  return (
    <section className="space-y-3" aria-labelledby={showHeading ? 'session-resources-title' : undefined}>
      {showHeading ? (
        <div>
          <h3 id="session-resources-title" className="text-sm font-semibold text-foreground">
            {msg('managedAgents.sessions.resources.title', 'Resources')}
          </h3>
          <p className="mt-1 text-sm text-muted-foreground">
            {msg(
              'managedAgents.sessions.resources.description',
              'Mount files, Git repositories, or memory stores into the session.',
            )}
          </p>
        </div>
      ) : null}

      {includeFiles
        ? resources.map((resource, index) => {
            const selectedFilename = files.find((file) => file.id === resource.fileId)?.filename;
            const mountPathInvalid =
              hasSessionFileMountPath(resource.mountPath) && !isValidSessionFileMountPath(resource.mountPath);
            return (
              <Card
                key={`file-${index}`}
                size="sm"
                className={cn(
                  'mx-px gap-3 py-3',
                  variant === 'plain' && 'mx-0 overflow-visible rounded-none bg-transparent py-0 ring-0',
                )}
              >
                {variant === 'cards' ? (
                  <CardHeader className="grid-cols-[1fr_auto] items-center px-3">
                    <CardTitle className="flex items-center gap-2 text-sm">
                      <FileText className="size-4 text-muted-foreground" aria-hidden />
                      {msg('managedAgents.sessions.resources.typeFile', 'File')}
                    </CardTitle>
                    <CardAction>
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon-sm"
                        aria-label={msg('managedAgents.sessions.resources.removeFile', 'Remove file resource {index}', {
                          index: index + 1,
                        })}
                        onClick={() => removeResource(index)}
                      >
                        <Trash2 aria-hidden />
                      </Button>
                    </CardAction>
                  </CardHeader>
                ) : null}
                <CardContent className={cn('space-y-3', variant === 'plain' ? 'px-0' : 'px-3')}>
                  <Field>
                    <div className="flex items-center justify-between gap-3">
                      <div className="flex items-center gap-1">
                        <FieldLabel htmlFor={`session-file-id-${index}`}>
                          {msg('managedAgents.sessions.resources.fileId', 'File ID')}
                        </FieldLabel>
                        <span className="text-destructive" aria-hidden>
                          *
                        </span>
                      </div>
                      <ButtonLink
                        href={`/workspaces/${encodeURIComponent(workspaceId)}/files`}
                        target="_blank"
                        rel="noreferrer"
                        variant="link"
                        size="xs"
                      >
                        {msg('managedAgents.sessions.resources.manageFiles', 'Manage files')}
                      </ButtonLink>
                    </div>
                    <SessionFileCombobox
                      id={`session-file-id-${index}`}
                      files={files}
                      loading={filesQuery.isPending}
                      failed={filesQuery.isError}
                      hasMore={Boolean(filesQuery.hasNextPage)}
                      loadingMore={filesQuery.isFetchingNextPage || refreshingFirstPage}
                      onOpen={() => {
                        void refreshFirstFilePage();
                      }}
                      onLoadMore={() => {
                        if (refreshingFirstPageRef.current || filesQuery.isFetchingNextPage) {
                          return;
                        }
                        void filesQuery.fetchNextPage();
                      }}
                      value={resource.fileId}
                      onChange={(fileId) => updateResource(index, { fileId })}
                    />
                  </Field>
                  <Field data-invalid={mountPathInvalid}>
                    <FieldLabel htmlFor={`session-file-mount-path-${index}`}>
                      {msg('managedAgents.sessions.resources.mountPathOptional', 'Mount path (optional)')}
                    </FieldLabel>
                    <InputGroup>
                      <InputGroupAddon align="inline-start" className="shrink-0 pr-0">
                        <InputGroupText className="text-foreground">{SESSION_FILE_UPLOADS_ROOT}/</InputGroupText>
                      </InputGroupAddon>
                      <InputGroupInput
                        id={`session-file-mount-path-${index}`}
                        value={resource.mountPath}
                        placeholder={
                          selectedFilename ?? msg('managedAgents.sessions.resources.mountPlaceholder', 'filename')
                        }
                        aria-invalid={mountPathInvalid}
                        onChange={(event) => updateResource(index, { mountPath: event.currentTarget.value })}
                      />
                    </InputGroup>
                    <FieldDescription>
                      {msg(
                        'managedAgents.sessions.resources.mountHelp',
                        'Files are mounted in the container under {path}.',
                        {
                          path: `${SESSION_FILE_UPLOADS_ROOT}/`,
                        },
                      )}
                    </FieldDescription>
                  </Field>
                </CardContent>
              </Card>
            );
          })
        : null}

      {onMemoryAttachesChange ? (
        <MemoryStoreResourceCards
          attaches={memoryAttaches}
          options={memoryStoreOptions}
          workspaceId={workspaceId}
          onChange={onMemoryAttachesChange}
        />
      ) : null}

      {showAddButton ? (
        <DropdownMenu>
          <DropdownMenuTrigger
            render={
              <Button type="button" variant="secondary">
                <Plus aria-hidden />
                {msg('managedAgents.sessions.resources.add', 'Add resource')}
                <ChevronDown aria-hidden />
              </Button>
            }
          />
          <DropdownMenuContent align="start">
            {includeFiles ? (
              <DropdownMenuItem onClick={() => onChange?.([...resources, { fileId: '', mountPath: '' }])}>
                <FileText aria-hidden />
                {msg('managedAgents.sessions.resources.typeFile', 'File')}
              </DropdownMenuItem>
            ) : null}
            {onMemoryAttachesChange ? (
              <DropdownMenuItem
                disabled={memoryAttaches.length >= MAX_MEMORY_ATTACHES}
                onClick={() => onMemoryAttachesChange([...memoryAttaches, emptyMemoryAttach()])}
              >
                <Database aria-hidden />
                {msg('managedAgents.memoryStores.kindTitle', 'Memory store')}
              </DropdownMenuItem>
            ) : null}
          </DropdownMenuContent>
        </DropdownMenu>
      ) : null}
    </section>
  );
}

function SessionFileCombobox({
  failed,
  files,
  hasMore,
  id,
  loading,
  loadingMore,
  onChange,
  onLoadMore,
  onOpen,
  value,
}: {
  failed: boolean;
  files: FileMetadataApiResponse[];
  hasMore: boolean;
  id: string;
  loading: boolean;
  loadingMore: boolean;
  onChange: (fileId: string) => void;
  onLoadMore: () => void;
  onOpen: () => void;
  value: string;
}) {
  const { msg } = useI18n();
  const selectedFile = files.find((file) => file.id === value) ?? null;
  const emptyText = loading
    ? msg('managedAgents.sessions.resources.loadingFiles', 'Loading files...')
    : failed
      ? msg('managedAgents.sessions.resources.loadFilesError', 'Could not load files')
      : msg('managedAgents.sessions.resources.noFiles', 'No files found');

  return (
    <Combobox
      items={files}
      value={selectedFile}
      required
      autoHighlight
      itemToStringLabel={fileOptionLabel}
      itemToStringValue={(file) => file.id}
      isItemEqualToValue={(file, selected) => file.id === selected.id}
      filter={(file, query) => fileSearchText(file).includes(query.toLocaleLowerCase())}
      onOpenChange={(open) => {
        if (open) onOpen();
      }}
      onValueChange={(file) => onChange(file?.id ?? '')}
    >
      <ComboboxInput
        id={id}
        required
        placeholder={
          loading
            ? msg('managedAgents.sessions.resources.loadingFiles', 'Loading files...')
            : msg('managedAgents.sessions.resources.selectFile', 'Select a file to mount to the session')
        }
        aria-label={msg('managedAgents.sessions.resources.fileId', 'File ID')}
      />
      <ComboboxContent>
        <ComboboxEmpty>{emptyText}</ComboboxEmpty>
        <ComboboxList>
          {(file: FileMetadataApiResponse) => (
            <ComboboxItem key={file.id} value={file}>
              <span className="min-w-0 truncate">{fileOptionLabel(file)}</span>
            </ComboboxItem>
          )}
        </ComboboxList>
        {hasMore ? (
          <div className="border-t border-border p-1">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="w-full justify-center"
              disabled={loadingMore}
              onClick={onLoadMore}
            >
              {msg('select.loadMore', 'Load more')}
            </Button>
          </div>
        ) : null}
      </ComboboxContent>
    </Combobox>
  );
}

function fileOptionLabel(file: FileMetadataApiResponse) {
  return `${file.filename} (${formatBytes(file.size_bytes)})`;
}

function fileSearchText(file: FileMetadataApiResponse) {
  return `${file.filename}\n${file.id}`.toLocaleLowerCase();
}
