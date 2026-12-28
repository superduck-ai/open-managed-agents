import { ChevronDown, Database, FileText, Plus, Trash2 } from 'lucide-react';
import { useCallback, useMemo, useState } from 'react';
import { anthropicBetaApi } from '@/shared/api/anthropic';
import {
  consolePickerScopeKey,
  resolveConsoleOrganizationUuid,
  searchConsoleFiles,
} from '@/shared/api/console-selector-search';
import { RESOURCE_ID_PATTERNS, useAsyncResourcePicker } from '@/shared/hooks/use-async-resource-picker';
import { useI18n } from '@/shared/i18n';
import { cn } from '@/shared/lib/utils';
import { AsyncResourceSelect } from '@/shared/ui/async-resource-select';
import { Button, ButtonLink } from '@/shared/ui/button';
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/shared/ui/card';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/shared/ui/dropdown-menu';
import { Field, FieldDescription, FieldLabel } from '@/shared/ui/field';
import { InputGroup, InputGroupAddon, InputGroupInput, InputGroupText } from '@/shared/ui/input-group';
import { useWorkspace } from '@/shared/workspaces/context';
import { retrieveFileMetadata } from '../api';
import { MemoryStoreResourceCards } from '../resources/MemoryStoresAttachField';
import { emptyMemoryAttach, MAX_MEMORY_ATTACHES } from '../resources/memory-attach';
import type {
  EntityOption,
  FileMetadataApiResponse,
  FileMetadataPageResponse,
  MemoryAttachFormValue,
  SessionFileResourceFormValue,
} from '../types';
import { formatBytes } from '../utils';
import { hasSessionFileMountPath, isValidSessionFileMountPath, SESSION_FILE_UPLOADS_ROOT } from './file-resource-path';

export { areSessionFileResourcesValid } from './file-resource-form';

const FILE_PICKER_PAGE_LIMIT = 20;

const getFileId = (file: FileMetadataApiResponse) => file.id;
const fileOptionLabel = (file: FileMetadataApiResponse) => `${file.filename} (${formatBytes(file.size_bytes)})`;

async function listFilesPickerPage(workspaceId: string, page: string | null) {
  const response = (await anthropicBetaApi.files.list<FileMetadataApiResponse>(
    { limit: FILE_PICKER_PAGE_LIMIT, ...(page ? { after_id: page } : {}) },
    workspaceId,
  )) as FileMetadataPageResponse;
  return {
    data: response.data ?? [],
    next_page: response.has_more && response.last_id ? response.last_id : null,
  };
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
  const includeFiles = Boolean(onChange);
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
        ? resources.map((resource, index) => (
            <SessionFileResourceCard
              key={`file-${index}`}
              index={index}
              resource={resource}
              variant={variant}
              workspaceId={workspaceId}
              onChange={(patch) => updateResource(index, patch)}
              onRemove={() => removeResource(index)}
            />
          ))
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

function SessionFileResourceCard({
  index,
  resource,
  variant,
  workspaceId,
  onChange,
  onRemove,
}: {
  index: number;
  resource: SessionFileResourceFormValue;
  variant: 'cards' | 'plain';
  workspaceId: string;
  onChange: (patch: Partial<SessionFileResourceFormValue>) => void;
  onRemove: () => void;
}) {
  const { msg } = useI18n();
  const { orgUuid: workspaceOrgUuid } = useWorkspace();
  const orgUuid = resolveConsoleOrganizationUuid(undefined, workspaceOrgUuid);
  const [open, setOpen] = useState(false);
  const selectedIds = useMemo(() => (resource.fileId ? [resource.fileId] : []), [resource.fileId]);

  const listPage = useCallback((page: string | null) => listFilesPickerPage(workspaceId, page), [workspaceId]);
  const searchPage = useMemo(() => {
    if (!orgUuid) return undefined;
    return (search: string, page: string | null) =>
      searchConsoleFiles<FileMetadataApiResponse>(orgUuid, workspaceId, {
        search,
        page,
        limit: FILE_PICKER_PAGE_LIMIT,
      });
  }, [orgUuid, workspaceId]);
  const retrieveById = useCallback((fileId: string) => retrieveFileMetadata(fileId, workspaceId), [workspaceId]);

  const picker = useAsyncResourcePicker({
    scopeKey: consolePickerScopeKey(orgUuid, workspaceId),
    queryKeyPrefix: ['file-picker'],
    enabled: open,
    selectedIds,
    listPage,
    searchPage,
    retrieveById,
    exactIdPattern: RESOURCE_ID_PATTERNS.file,
    getId: getFileId,
    getLabel: fileOptionLabel,
    localMatch: (file, queryLower) =>
      file.filename.toLowerCase().includes(queryLower) || file.id.toLowerCase().includes(queryLower),
  });

  const selectedFilename = resource.fileId ? picker.resolvedSelectedMap.get(resource.fileId)?.filename : undefined;
  const mountPathInvalid =
    hasSessionFileMountPath(resource.mountPath) && !isValidSessionFileMountPath(resource.mountPath);

  return (
    <Card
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
              onClick={onRemove}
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
          <AsyncResourceSelect
            id={`session-file-id-${index}`}
            ariaLabel={msg('managedAgents.sessions.resources.fileId', 'File ID')}
            picker={picker}
            getId={getFileId}
            getLabel={fileOptionLabel}
            selectedIds={selectedIds}
            open={open}
            onOpenChange={setOpen}
            onSelect={(fileId) => onChange({ fileId })}
            onClear={() => onChange({ fileId: '' })}
            clearable
            required
            placeholder={msg('managedAgents.sessions.resources.selectFile', 'Select a file to mount to the session')}
            messages={{
              loading: msg('managedAgents.sessions.resources.loadingFiles', 'Loading files...'),
              error: msg('managedAgents.sessions.resources.loadFilesError', 'Could not load files'),
              noneExist: msg('managedAgents.sessions.resources.noFiles', 'No files found'),
              noMatch: msg('managedAgents.sessions.resources.noFiles', 'No files found'),
            }}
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
              placeholder={selectedFilename ?? msg('managedAgents.sessions.resources.mountPlaceholder', 'filename')}
              aria-invalid={mountPathInvalid}
              onChange={(event) => onChange({ mountPath: event.currentTarget.value })}
            />
          </InputGroup>
          <FieldDescription>
            {msg('managedAgents.sessions.resources.mountHelp', 'Files are mounted in the container under {path}.', {
              path: `${SESSION_FILE_UPLOADS_ROOT}/`,
            })}
          </FieldDescription>
        </Field>
      </CardContent>
    </Card>
  );
}
