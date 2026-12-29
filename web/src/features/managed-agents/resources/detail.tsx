import { useQueryClient } from '@tanstack/react-query';
import { useWorkspace } from '../../../shared/workspaces/context';
import clsx from 'clsx';
import {
  AlertCircle,
  Archive,
  ChevronDown,
  ChevronRight,
  Code2,
  Copy,
  Database,
  Download,
  Eye,
  FileText,
  Folder,
  FolderOpen,
  Loader2,
  MoreVertical,
  Pencil,
  Plus,
  X,
} from 'lucide-react';
import { type FormEvent, useEffect, useMemo, useRef, useState } from 'react';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { Button } from '../../../shared/ui/button';
import { Card, CardContent } from '../../../shared/ui/card';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '../../../shared/ui/dropdown-menu';
import { toast } from '../../../shared/ui/sonner';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '../../../shared/ui/tabs';
import { Textarea } from '../../../shared/ui/textarea';
import { relativeTime } from '../agents/model';
import {
  archiveManagedEntity,
  createMemory,
  deleteManagedEntity,
  deleteMemory,
  listDeploymentRuns,
  listMemories,
  listSessionEvents,
  listSessionResources,
  listSessionThreads,
  retrieveManagedEntity,
  retrieveMemory,
  updateManagedEntity,
  updateMemory,
} from '../api';
import { ManagedDetailBreadcrumb } from '../components/breadcrumbs';
import {
  ConfirmEntityDialog,
  DetailCard,
  DetailTableCard,
  ManagedTextArea,
  ManagedTextField,
  StatusPill,
} from '../components/common';
import {
  entityActionLabel,
  entityKindLabel,
  entityKindTitle,
  managedColumnLabel,
  managedToastMessage,
  resourceTitle,
} from '../labels';
import {
  type DeploymentApiResponse,
  type DeploymentRunApiResponse,
  type EnvironmentApiResponse,
  type I18nMsg,
  type ManagedEntityApiResponse,
  type ManagedEntityFormValues,
  type ManagedEntitySection,
  type MemoryApiResponse,
  type MemoryBranchState,
  type MemoryFormValues,
  type MemoryStoreApiResponse,
  type MemoryTreeNode,
  type MemoryViewMode,
  type ResourceConfig,
  type SessionApiResponse,
  type SessionResourceApiResponse,
  type SessionThreadApiResponse,
  type VaultApiResponse,
  type VaultCredentialApiResponse,
} from '../types';
import {
  compactEntityId,
  copyText,
  downloadTextFile,
  errorMessage,
  formatBytes,
  navigateToInternalHref,
  formatKilobytes,
  managedEntityDetailHref,
  managedEntityListHref,
} from '../utils';
import { ManagedEntityDialog, MemoryDialog } from './dialogs';
import { VaultCredentialsPanel } from './vault-credentials-panel';
import {
  buildMemoryTreeNodes,
  deploymentRunStatus,
  detailRowsForEntity,
  entityAgentId,
  entityDescription,
  entityDisplayName,
  initialFormValues,
  initialSelectedMemoryId,
  loadedMemoryRowsFromBranches,
  localizedEntityStatusLabel,
  memoryBranchFromPage,
  memoryFileName,
  memoryFolderPathsFromBranches,
  memoryFolderPathsFromRows,
  memoryPreviewContent,
  normalizeMemoryFolderPath,
  removeMemoryFromBranches,
  sortMemoryRows,
  statusPillTone,
  updateMemoryQueryParam,
  upsertMemoryInBranch,
  upsertMemoryInBranches,
} from './model';
import { EnvironmentArchivedNotice, EnvironmentReadOnlySections, EnvironmentWorkPanel } from './environment-details';
import { EnvironmentInlineEditor } from './environment';
import { environmentErrorMessage, environmentScopeLabel, localizedRelativeTime } from './environment-model';
import {
  cancelManagedEntitiesQueries,
  invalidateManagedEntitiesCache,
  pruneManagedEntityFromCache,
  syncArchivedAgentDetailDeploymentCache,
} from '../query-keys';

export function ManagedEntityDetailPage({
  config,
  entityId,
}: {
  config: ResourceConfig & { section: ManagedEntitySection };
  entityId: string;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const formatters = useFormatters();
  const { activeWorkspaceId } = useWorkspace();
  const [entity, setEntity] = useState<ManagedEntityApiResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [editing, setEditing] = useState(false);
  const editTriggerRef = useRef<HTMLButtonElement>(null);
  const [mutationError, setMutationError] = useState<string | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  const [confirmAction, setConfirmAction] = useState<'archive' | 'delete' | null>(null);
  const [busyAction, setBusyAction] = useState<'archive' | 'delete' | null>(null);

  useEffect(() => {
    let active = true;
    void (async () => {
      await Promise.resolve();
      if (!active) {
        return;
      }
      setLoading(true);
      setLoadError(null);
      try {
        const value = await retrieveManagedEntity(config.section, entityId, activeWorkspaceId);
        if (active) {
          setEntity(value);
          setLoading(false);
        }
      } catch (error) {
        if (active) {
          setEntity(null);
          setLoadError(
            config.section === 'environments' ? environmentErrorMessage(error, 'load', msg) : errorMessage(error),
          );
          setLoading(false);
        }
      }
    })();
    return () => {
      active = false;
    };
  }, [activeWorkspaceId, config.section, entityId, msg, refreshKey]);

  const listHref = managedEntityListHref(activeWorkspaceId, config.section);
  const listLabel = resourceTitle(config, msg);
  const label = entity ? entityDisplayName(config.section, entity) : entityId;

  const handleArchive = async () => {
    if (!entity) {
      return;
    }
    setBusyAction('archive');
    setMutationError(null);
    try {
      const updated = await archiveManagedEntity(config.section, entity.id, activeWorkspaceId);
      setEntity(updated);
      await cancelManagedEntitiesQueries(queryClient, activeWorkspaceId, config.section);
      void invalidateManagedEntitiesCache(queryClient, activeWorkspaceId, config.section);
      if (config.section === 'deployments') {
        await syncArchivedAgentDetailDeploymentCache(
          queryClient,
          activeWorkspaceId,
          entityAgentId(updated) || entityAgentId(entity) || undefined,
        );
      }
      setEditing(false);
      setConfirmAction(null);
      toast.success(managedToastMessage(config.section, 'archived', msg));
    } catch (error) {
      setMutationError(
        config.section === 'environments' ? environmentErrorMessage(error, 'archive', msg) : errorMessage(error),
      );
      setConfirmAction(null);
    } finally {
      setBusyAction(null);
    }
  };

  const handleDelete = async () => {
    if (!entity) {
      return;
    }
    setBusyAction('delete');
    setMutationError(null);
    try {
      await deleteManagedEntity(config.section, entity.id, activeWorkspaceId);
      await cancelManagedEntitiesQueries(queryClient, activeWorkspaceId, config.section);
      pruneManagedEntityFromCache(queryClient, activeWorkspaceId, config.section, entity.id);
      void invalidateManagedEntitiesCache(queryClient, activeWorkspaceId, config.section);
      setConfirmAction(null);
      setBusyAction(null);
      navigateToInternalHref(listHref);
    } catch (error) {
      setMutationError(
        config.section === 'environments' ? environmentErrorMessage(error, 'delete', msg) : errorMessage(error),
      );
      setConfirmAction(null);
      setBusyAction(null);
    }
  };

  const handleSave = async (values: ManagedEntityFormValues) => {
    if (!entity) {
      return;
    }
    setMutationError(null);
    const updated = await updateManagedEntity(config.section, entity.id, values, activeWorkspaceId);
    setEntity(updated);
    void invalidateManagedEntitiesCache(queryClient, activeWorkspaceId, config.section);
    if (config.section === 'deployments') {
      const beforeAgentId = entityAgentId(entity);
      const afterAgentId = entityAgentId(updated);
      const targetAgentId =
        beforeAgentId && afterAgentId && beforeAgentId !== afterAgentId
          ? undefined
          : afterAgentId || beforeAgentId || undefined;
      await syncArchivedAgentDetailDeploymentCache(queryClient, activeWorkspaceId, targetAgentId);
    }
    if (config.section !== 'deployments') {
      setEditing(false);
      setRefreshKey((value) => value + 1);
    }
    toast.success(managedToastMessage(config.section, 'updated', msg));
  };

  if (loading) {
    return (
      <section className="min-h-[calc(100vh-48px)] text-foreground">
        <ManagedDetailBreadcrumb listHref={listHref} listLabel={listLabel} />
        <div className="mt-14 text-sm text-muted-foreground">
          {config.section === 'environments'
            ? msg('managedAgents.environments.loadingSingle', 'Loading environment...')
            : msg('managedAgents.common.loadingEntity', 'Loading {label}...', {
                label: entityKindLabel(config.section, msg),
              })}
        </div>
      </section>
    );
  }

  if (!entity || loadError) {
    return (
      <section className="min-h-[calc(100vh-48px)] text-foreground">
        <ManagedDetailBreadcrumb listHref={listHref} listLabel={listLabel} />
        <Alert variant="destructive" className="mt-6 max-w-xl">
          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
          <AlertDescription>
            {loadError ||
              (config.section === 'environments'
                ? msg('managedAgents.environments.errors.notFound', 'Environment not found.')
                : msg('managedAgents.common.notFoundEntity', '{label} not found', {
                    label: entityKindTitle(config.section, msg),
                  }))}
          </AlertDescription>
        </Alert>
      </section>
    );
  }

  if (config.section === 'memory-stores') {
    return (
      <section className="min-h-[calc(100vh-48px)] text-foreground">
        <MemoryStorePanel
          store={entity as MemoryStoreApiResponse}
          workspaceId={activeWorkspaceId}
          refreshKey={refreshKey}
          onRefresh={() => setRefreshKey((value) => value + 1)}
          variant="page"
          listHref={listHref}
        />
      </section>
    );
  }

  if (config.section === 'credential-vaults') {
    return (
      <VaultDetailPage
        vault={entity as VaultApiResponse}
        workspaceId={activeWorkspaceId}
        listHref={listHref}
        listLabel={listLabel}
        refreshKey={refreshKey}
        mutationError={mutationError}
        busyAction={busyAction}
        onRefresh={() => setRefreshKey((value) => value + 1)}
        onVaultUpdated={setEntity}
        onMutationError={setMutationError}
        onBusyAction={setBusyAction}
      />
    );
  }

  const archived = Boolean(entity.archived_at);

  return (
    <section className="min-h-[calc(100vh-48px)] text-foreground">
      {confirmAction ? (
        <ConfirmEntityDialog
          action={confirmAction}
          section={config.section}
          entity={entity}
          busy={busyAction === confirmAction}
          onCancel={() => {
            if (!busyAction) {
              setConfirmAction(null);
            }
          }}
          onConfirm={() => {
            if (confirmAction === 'archive') {
              void handleArchive();
              return;
            }
            void handleDelete();
          }}
        />
      ) : null}

      {editing && config.section === 'deployments' ? (
        <ManagedEntityDialog
          section="deployments"
          returnFocus={editTriggerRef}
          title={entityActionLabel('edit', 'deployments', msg)}
          entity={entity}
          workspaceId={activeWorkspaceId}
          onClose={() => {
            setEditing(false);
          }}
          onSubmit={handleSave}
        />
      ) : null}

      <ManagedDetailBreadcrumb listHref={listHref} listLabel={listLabel} currentLabel={label} className="mb-5" />

      <header className="mb-7 flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0">
          <h1 className="truncate text-2xl font-semibold leading-tight text-foreground">{label}</h1>
          <div className="mt-3 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
            {config.section === 'environments' ? (
              <span className="text-foreground">{msg('managedAgents.environments.cloud', 'Cloud')}</span>
            ) : null}
            <StatusPill tone={statusPillTone(config.section, entity)}>
              {localizedEntityStatusLabel(config.section, entity, msg)}
            </StatusPill>
            <Button
              type="button"
              variant="outline"
              size="xs"
              className="max-w-[260px] font-mono text-xs text-foreground"
              onClick={() => void copyText(entity.id)}
            >
              <Copy className="size-3.5" aria-hidden />
              <span className="truncate">{compactEntityId(entity.id)}</span>
            </Button>
            <span>
              {config.section === 'environments'
                ? msg('managedAgents.common.lastUpdated', 'Last updated')
                : msg('common.created', 'Created')}{' '}
              {config.section === 'environments'
                ? localizedRelativeTime(entity.updated_at, formatters.relativeTime)
                : relativeTime(entity.created_at, formatters.relativeTime)}
            </span>
          </div>
        </div>
        <div className="flex items-center gap-2">
          <Button ref={editTriggerRef} type="button" size="lg" disabled={archived} onClick={() => setEditing(true)}>
            {msg('common.edit', 'Edit')}
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <Button
                  type="button"
                  variant="outline"
                  size="icon-lg"
                  aria-label={msg('managedAgents.common.moreActions', 'More actions')}
                  disabled={Boolean(busyAction)}
                  className="text-foreground disabled:cursor-wait disabled:text-muted-foreground/70"
                />
              }
            >
              <MoreVertical className="size-4" aria-hidden />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-[154px]">
              <DropdownMenuItem
                disabled={archived || busyAction === 'archive'}
                onClick={() => setConfirmAction('archive')}
              >
                <Archive className="size-4" aria-hidden />
                {msg('common.archive', 'Archive')}
              </DropdownMenuItem>
              {config.section !== 'deployments' ? (
                <DropdownMenuItem
                  variant="destructive"
                  disabled={busyAction === 'delete'}
                  onClick={() => setConfirmAction('delete')}
                >
                  <X className="size-4" aria-hidden />
                  {msg('common.delete', 'Delete')}
                </DropdownMenuItem>
              ) : null}
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>

      {mutationError ? (
        <Alert variant="destructive" className="mb-4 max-w-xl">
          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
          <AlertDescription>{mutationError}</AlertDescription>
        </Alert>
      ) : null}

      {config.section === 'environments' && archived ? <EnvironmentArchivedNotice /> : null}

      {editing && config.section !== 'deployments' ? (
        <ManagedEntityInlineEditor
          section={config.section}
          entity={entity}
          workspaceId={activeWorkspaceId}
          onCancel={() => setEditing(false)}
          onSaved={(updated) => {
            setEntity(updated);
            setEditing(false);
            toast.success(managedToastMessage(config.section, 'updated', msg));
            setRefreshKey((value) => value + 1);
          }}
          onSubmit={handleSave}
        />
      ) : (
        <>
          <ManagedEntityOverview section={config.section} entity={entity} />
          <ManagedEntityNestedPanel
            section={config.section}
            entity={entity}
            workspaceId={activeWorkspaceId}
            refreshKey={refreshKey}
            onRefresh={() => setRefreshKey((value) => value + 1)}
          />
        </>
      )}
    </section>
  );
}

function vaultDetailDateLabel(
  value: string,
  formatDate: (value: string | number | Date, options?: Intl.DateTimeFormatOptions) => string,
): string {
  const timestamp = Date.parse(value);
  if (!Number.isFinite(timestamp)) {
    return '—';
  }
  return formatDate(value, { month: 'short', day: 'numeric' });
}

function VaultDetailPage({
  vault,
  workspaceId,
  listHref,
  listLabel,
  refreshKey,
  mutationError,
  busyAction,
  onRefresh,
  onVaultUpdated,
  onMutationError,
  onBusyAction,
}: {
  vault: VaultApiResponse;
  workspaceId: string;
  listHref: string;
  listLabel: string;
  refreshKey: number;
  mutationError: string | null;
  busyAction: 'archive' | 'delete' | null;
  onRefresh: () => void;
  onVaultUpdated: (entity: ManagedEntityApiResponse) => void;
  onMutationError: (error: string | null) => void;
  onBusyAction: (action: 'archive' | 'delete' | null) => void;
}) {
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const formatters = useFormatters();
  const [editing, setEditing] = useState(false);
  const [confirmAction, setConfirmAction] = useState<'archive' | 'delete' | null>(null);
  const [credentialDialog, setCredentialDialog] = useState<{
    mode: 'create' | 'edit';
    credential?: VaultCredentialApiResponse;
    firstCredential?: boolean;
  } | null>(null);

  const credentialTriggerRef = useRef<HTMLButtonElement>(null);
  const archived = Boolean(vault.archived_at);
  const label = entityDisplayName('credential-vaults', vault);
  const createdLabel = vaultDetailDateLabel(vault.created_at, formatters.date);
  const updatedLabel = vaultDetailDateLabel(vault.updated_at, formatters.date);

  useEffect(() => {
    const params = new URLSearchParams(window.location.search);
    if (params.get('addCredential') !== '1') {
      return;
    }
    setCredentialDialog({ mode: 'create', firstCredential: true });
    params.delete('addCredential');
    const search = params.toString();
    window.history.replaceState(
      null,
      '',
      `${window.location.pathname}${search ? `?${search}` : ''}${window.location.hash}`,
    );
  }, []);

  const handleArchive = async () => {
    onBusyAction('archive');
    onMutationError(null);
    try {
      const updated = await archiveManagedEntity('credential-vaults', vault.id, workspaceId);
      onVaultUpdated(updated);
      await cancelManagedEntitiesQueries(queryClient, workspaceId, 'credential-vaults');
      void invalidateManagedEntitiesCache(queryClient, workspaceId, 'credential-vaults');
      setEditing(false);
      setConfirmAction(null);
      toast.success(managedToastMessage('credential-vaults', 'archived', msg));
    } catch (error) {
      onMutationError(errorMessage(error));
      setConfirmAction(null);
    } finally {
      onBusyAction(null);
    }
  };

  const handleDelete = async () => {
    onBusyAction('delete');
    onMutationError(null);
    try {
      await deleteManagedEntity('credential-vaults', vault.id, workspaceId);
      await cancelManagedEntitiesQueries(queryClient, workspaceId, 'credential-vaults');
      pruneManagedEntityFromCache(queryClient, workspaceId, 'credential-vaults', vault.id);
      void invalidateManagedEntitiesCache(queryClient, workspaceId, 'credential-vaults');
      setConfirmAction(null);
      onBusyAction(null);
      navigateToInternalHref(listHref);
    } catch (error) {
      onMutationError(errorMessage(error));
      setConfirmAction(null);
      onBusyAction(null);
    }
  };

  const handleSave = async (values: ManagedEntityFormValues) => {
    onMutationError(null);
    const updated = await updateManagedEntity('credential-vaults', vault.id, values, workspaceId);
    onVaultUpdated(updated);
    void invalidateManagedEntitiesCache(queryClient, workspaceId, 'credential-vaults');
    setEditing(false);
    toast.success(managedToastMessage('credential-vaults', 'updated', msg));
    onRefresh();
  };

  return (
    <section className="min-h-[calc(100vh-48px)] text-foreground">
      {confirmAction ? (
        <ConfirmEntityDialog
          action={confirmAction}
          section="credential-vaults"
          entity={vault}
          busy={busyAction === confirmAction}
          onCancel={() => {
            if (!busyAction) {
              setConfirmAction(null);
            }
          }}
          onConfirm={() => {
            if (confirmAction === 'archive') {
              void handleArchive();
              return;
            }
            void handleDelete();
          }}
        />
      ) : null}

      <ManagedDetailBreadcrumb listHref={listHref} listLabel={listLabel} currentLabel={label} className="mb-5" />

      <header className="mb-7 flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1 basis-64">
          <div className="flex min-w-0 items-center gap-3">
            <h1 className="truncate text-2xl font-medium leading-tight text-foreground" title={label}>
              {label}
            </h1>
            <StatusPill tone={statusPillTone('credential-vaults', vault)}>
              {archived ? msg('common.archived', 'Archived') : msg('common.active', 'Active')}
            </StatusPill>
          </div>
          <div className="mt-3 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
            <span className="rounded-md bg-secondary px-2 py-1 font-mono text-xs text-foreground">{vault.id}</span>
            <span>
              {msg('common.created', 'Created')} {createdLabel}
            </span>
            <span>
              {msg('managedAgents.common.updated', 'Updated')} {updatedLabel}
            </span>
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button
            type="button"
            size="lg"
            ref={credentialTriggerRef}
            disabled={archived || editing}
            onClick={() => setCredentialDialog({ mode: 'create' })}
          >
            <Plus className="size-4" aria-hidden />
            {msg('managedAgents.credentialVaults.credentialDialog.add', 'Add credential')}
          </Button>
          <DropdownMenu>
            <DropdownMenuTrigger
              render={
                <Button
                  type="button"
                  variant="outline"
                  size="icon-lg"
                  aria-label={msg('managedAgents.common.moreActions', 'More actions')}
                  disabled={Boolean(busyAction)}
                  className="text-foreground disabled:cursor-wait disabled:text-muted-foreground/70"
                />
              }
            >
              <MoreVertical className="size-4" aria-hidden />
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end" className="w-[154px]">
              <DropdownMenuItem disabled={archived || editing} onClick={() => setEditing(true)}>
                <Pencil className="size-4" aria-hidden />
                {msg('common.edit', 'Edit')}
              </DropdownMenuItem>
              <DropdownMenuItem
                disabled={archived || busyAction === 'archive'}
                onClick={() => setConfirmAction('archive')}
              >
                <Archive className="size-4" aria-hidden />
                {msg('common.archive', 'Archive')}
              </DropdownMenuItem>
              <DropdownMenuItem
                variant="destructive"
                disabled={busyAction === 'delete'}
                onClick={() => setConfirmAction('delete')}
              >
                <X className="size-4" aria-hidden />
                {msg('common.delete', 'Delete')}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </header>

      {mutationError ? (
        <Alert variant="destructive" className="mb-4 max-w-xl">
          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
          <AlertDescription>{mutationError}</AlertDescription>
        </Alert>
      ) : null}

      {editing ? (
        <ManagedEntityInlineEditor
          section="credential-vaults"
          entity={vault}
          workspaceId={workspaceId}
          onCancel={() => setEditing(false)}
          onSaved={(updated) => {
            onVaultUpdated(updated);
            setEditing(false);
            toast.success(managedToastMessage('credential-vaults', 'updated', msg));
            onRefresh();
          }}
          onSubmit={handleSave}
        />
      ) : (
        <VaultCredentialsPanel
          vault={vault}
          workspaceId={workspaceId}
          refreshKey={refreshKey}
          onRefresh={onRefresh}
          dialog={credentialDialog}
          returnFocus={credentialTriggerRef}
          onDialogChange={setCredentialDialog}
        />
      )}
    </section>
  );
}

export function ManagedEntityOverview({
  section,
  entity,
}: {
  section: ManagedEntitySection;
  entity: ManagedEntityApiResponse;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const rows =
    section === 'environments'
      ? [
          {
            label: msg('common.status', 'Status'),
            value: entity.archived_at ? msg('common.archived', 'Archived') : msg('common.active', 'Active'),
          },
          {
            label: msg('managedAgents.environments.overview.type', 'Type'),
            value: msg('managedAgents.environments.cloud', 'Cloud'),
          },
          {
            label: msg('managedAgents.environments.overview.scope', 'Scope'),
            value: environmentScopeLabel((entity as EnvironmentApiResponse).scope, msg),
          },
          {
            label: msg('common.created', 'Created'),
            value: localizedRelativeTime(entity.created_at, formatters.relativeTime),
          },
        ]
      : detailRowsForEntity(section, entity, msg, formatters.relativeTime);
  return (
    <DetailCard
      title={msg('managedAgents.common.overview', 'Overview')}
      description={entityDescription(entity) || undefined}
    >
      <Card size="sm" className="gap-0 py-0">
        <CardContent className="px-0">
          <dl className="grid gap-[0.5px] bg-border md:grid-cols-2">
            {rows.map((row) => (
              <div key={row.label} className="bg-card px-4 py-3">
                <dt className="text-xs font-medium text-muted-foreground">{row.label}</dt>
                <dd className="mt-1 min-h-5 truncate text-sm text-foreground">{row.value}</dd>
              </div>
            ))}
          </dl>
        </CardContent>
      </Card>
      {section === 'environments' ? <EnvironmentReadOnlySections entity={entity as EnvironmentApiResponse} /> : null}
    </DetailCard>
  );
}

export function ManagedEntityInlineEditor({
  section,
  entity,
  workspaceId,
  onCancel,
  onSaved,
  onSubmit,
}: {
  section: ManagedEntitySection;
  entity: ManagedEntityApiResponse;
  workspaceId: string;
  onCancel: () => void;
  onSaved: (entity: ManagedEntityApiResponse) => void;
  onSubmit: (values: ManagedEntityFormValues) => Promise<void>;
}) {
  if (section === 'environments') {
    return (
      <EnvironmentInlineEditor
        entity={entity as EnvironmentApiResponse}
        workspaceId={workspaceId}
        onCancel={onCancel}
        onSaved={onSaved}
      />
    );
  }

  return <GenericManagedEntityInlineEditor section={section} entity={entity} onCancel={onCancel} onSubmit={onSubmit} />;
}

export function GenericManagedEntityInlineEditor({
  section,
  entity,
  onCancel,
  onSubmit,
}: {
  section: ManagedEntitySection;
  entity: ManagedEntityApiResponse;
  onCancel: () => void;
  onSubmit: (values: ManagedEntityFormValues) => Promise<void>;
}) {
  const { msg } = useI18n();
  const [values, setValues] = useState<ManagedEntityFormValues>(() => initialFormValues(section, entity));
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasDescription = section === 'deployments' || section === 'memory-stores';

  const submit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (!values.name.trim()) {
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      await onSubmit(values);
    } catch (submitError) {
      setError(errorMessage(submitError));
      setSubmitting(false);
    }
  };

  return (
    <DetailCard title={entityActionLabel('edit', section, msg)}>
      <form className="max-w-[760px] space-y-4" onSubmit={submit}>
        <ManagedTextField
          label={
            section === 'sessions' ? msg('managedAgents.sessions.fieldTitle', 'Title') : msg('common.name', 'Name')
          }
          value={values.name}
          onChange={(name) => setValues((current) => ({ ...current, name }))}
          autoFocus
        />
        {hasDescription ? (
          <ManagedTextArea
            label={msg('common.description', 'Description')}
            value={values.description}
            onChange={(description) => setValues((current) => ({ ...current, description }))}
          />
        ) : null}
        {section === 'sessions' || section === 'deployments' ? (
          <div className="grid gap-4 md:grid-cols-2">
            <ManagedTextField
              label={msg('managedAgents.common.agent', 'Agent')}
              value={values.agentId}
              onChange={(agentId) => setValues((current) => ({ ...current, agentId }))}
            />
            <ManagedTextField
              label={msg('managedAgents.environments.kindTitle', 'Environment')}
              value={values.environmentId}
              onChange={(environmentId) => setValues((current) => ({ ...current, environmentId }))}
            />
          </div>
        ) : null}
        {error ? <p className="text-sm text-destructive">{error}</p> : null}
        <div className="flex gap-2">
          <Button type="submit" size="lg" disabled={submitting || !values.name.trim()}>
            {submitting ? msg('common.saving', 'Saving...') : msg('common.saveChanges', 'Save changes')}
          </Button>
          <Button type="button" variant="secondary" size="lg" onClick={onCancel}>
            {msg('common.cancel', 'Cancel')}
          </Button>
        </div>
      </form>
    </DetailCard>
  );
}

export function ManagedEntityNestedPanel({
  section,
  entity,
  workspaceId,
  refreshKey,
  onRefresh,
}: {
  section: ManagedEntitySection;
  entity: ManagedEntityApiResponse;
  workspaceId: string;
  refreshKey: number;
  onRefresh: () => void;
}) {
  if (section === 'credential-vaults') {
    return (
      <VaultCredentialsPanel
        vault={entity as VaultApiResponse}
        workspaceId={workspaceId}
        refreshKey={refreshKey}
        onRefresh={onRefresh}
      />
    );
  }
  if (section === 'memory-stores') {
    return (
      <MemoryStorePanel
        store={entity as MemoryStoreApiResponse}
        workspaceId={workspaceId}
        refreshKey={refreshKey}
        onRefresh={onRefresh}
      />
    );
  }
  if (section === 'deployments') {
    return (
      <DeploymentRunsPanel
        deployment={entity as DeploymentApiResponse}
        workspaceId={workspaceId}
        refreshKey={refreshKey}
      />
    );
  }
  if (section === 'environments') {
    return (
      <EnvironmentWorkPanel
        environment={entity as EnvironmentApiResponse}
        workspaceId={workspaceId}
        refreshKey={refreshKey}
      />
    );
  }
  return (
    <SessionNestedPanel session={entity as SessionApiResponse} workspaceId={workspaceId} refreshKey={refreshKey} />
  );
}

export function DeploymentRunsPanel({
  deployment,
  workspaceId,
  refreshKey,
}: {
  deployment: DeploymentApiResponse;
  workspaceId: string;
  refreshKey: number;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const [state, setState] = useState<{ loading: boolean; error: string | null; data: DeploymentRunApiResponse[] }>({
    loading: true,
    error: null,
    data: [],
  });
  useEffect(() => {
    let active = true;
    void (async () => {
      await Promise.resolve();
      if (!active) {
        return;
      }
      setState((current) => ({ ...current, loading: true, error: null }));
      try {
        const page = await listDeploymentRuns(deployment.id, workspaceId);
        if (active) {
          setState({ loading: false, error: null, data: [...(page.data ?? [])].reverse() });
        }
      } catch (error) {
        if (active) {
          setState({
            loading: false,
            error: msg(
              'managedAgents.deployments.runs.loadError',
              'Could not load deployment runs. Server detail: {detail}',
              { detail: [...errorMessage(error)].slice(0, 500).join('') },
            ),
            data: [],
          });
        }
      }
    })();
    return () => {
      active = false;
    };
  }, [deployment.id, msg, refreshKey, workspaceId]);

  return (
    <DetailTableCard
      title={msg('managedAgents.deployments.runs.title', 'Deployment runs')}
      loading={state.loading}
      error={state.error}
      emptyTitle={msg('managedAgents.deployments.runs.empty', 'No deployment runs yet')}
      columns={['ID', 'Status', 'Trigger', 'Session', 'Created'].map((column) => managedColumnLabel(column, msg))}
      rows={state.data.map((run) => [
        compactEntityId(run.id),
        deploymentRunStatus(run, msg),
        localizedRunTrigger(run, msg),
        run.session_id ? (
          <a
            className="font-sans text-sm text-foreground underline-offset-2 hover:underline"
            href={`${managedEntityDetailHref(workspaceId, 'sessions', run.session_id)}?from_deployment=${encodeURIComponent(deployment.id)}&from_run=${encodeURIComponent(run.id)}`}
            target="_blank"
            rel="noreferrer"
          >
            {compactEntityId(run.session_id)}
          </a>
        ) : (
          '—'
        ),
        relativeTime(run.created_at, formatters.relativeTime),
      ])}
    />
  );
}

function localizedRunTrigger(run: DeploymentRunApiResponse, msg: I18nMsg) {
  if (!run.trigger_context) return '—';
  return run.trigger_context.type === 'schedule'
    ? msg('managedAgents.deployments.trigger.scheduled', 'Scheduled')
    : msg('managedAgents.deployments.trigger.manual', 'Manual');
}

export function SessionNestedPanel({
  session,
  workspaceId,
  refreshKey,
}: {
  session: SessionApiResponse;
  workspaceId: string;
  refreshKey: number;
}) {
  const { msg } = useI18n();
  const formatters = useFormatters();
  const [resources, setResources] = useState<{
    loading: boolean;
    error: string | null;
    data: SessionResourceApiResponse[];
  }>({ loading: true, error: null, data: [] });
  const [threads, setThreads] = useState<{ loading: boolean; error: string | null; data: SessionThreadApiResponse[] }>({
    loading: true,
    error: null,
    data: [],
  });
  const [events, setEvents] = useState<{ loading: boolean; error: string | null; data: Record<string, unknown>[] }>({
    loading: true,
    error: null,
    data: [],
  });

  useEffect(() => {
    let active = true;
    void (async () => {
      await Promise.resolve();
      if (!active) {
        return;
      }
      setResources((current) => ({ ...current, loading: true, error: null }));
      setThreads((current) => ({ ...current, loading: true, error: null }));
      setEvents((current) => ({ ...current, loading: true, error: null }));
      void listSessionResources(session.id, workspaceId)
        .then((page) => active && setResources({ loading: false, error: null, data: page.data ?? [] }))
        .catch((error) => active && setResources({ loading: false, error: errorMessage(error), data: [] }));
      void listSessionThreads(session.id, workspaceId)
        .then((page) => active && setThreads({ loading: false, error: null, data: page.data ?? [] }))
        .catch((error) => active && setThreads({ loading: false, error: errorMessage(error), data: [] }));
      void listSessionEvents(session.id, workspaceId)
        .then((page) => active && setEvents({ loading: false, error: null, data: page.data ?? [] }))
        .catch((error) => active && setEvents({ loading: false, error: errorMessage(error), data: [] }));
    })();
    return () => {
      active = false;
    };
  }, [refreshKey, session.id, workspaceId]);

  return (
    <div className="space-y-6">
      <DetailTableCard
        title={msg('managedAgents.sessions.nested.resourcesTitle', 'Resources')}
        description={msg(
          'managedAgents.sessions.nested.resourcesDescription',
          'Mounted files, repositories, and memory stores for this session.',
        )}
        loading={resources.loading}
        error={resources.error}
        emptyTitle={msg('managedAgents.sessions.nested.noResources', 'No resources mounted')}
        columns={['ID', 'Type', 'Created'].map((column) => managedColumnLabel(column, msg))}
        rows={resources.data.map((resource) => [
          String(resource.id || '—'),
          String(resource.type || resource.resource_type || 'resource'),
          typeof resource.created_at === 'string' ? relativeTime(resource.created_at, formatters.relativeTime) : '—',
        ])}
      />
      <DetailTableCard
        title={msg('managedAgents.sessions.nested.threadsTitle', 'Threads')}
        description={msg(
          'managedAgents.sessions.nested.threadsDescription',
          'Conversation threads created inside this session.',
        )}
        loading={threads.loading}
        error={threads.error}
        emptyTitle={msg('managedAgents.sessions.nested.noThreads', 'No threads yet')}
        columns={['ID', 'Status', 'Created'].map((column) => managedColumnLabel(column, msg))}
        rows={threads.data.map((thread) => [
          compactEntityId(thread.id),
          thread.archived_at ? msg('common.archived', 'Archived') : msg('common.active', 'Active'),
          relativeTime(thread.created_at, formatters.relativeTime),
        ])}
      />
      <DetailTableCard
        title={msg('managedAgents.sessions.nested.eventsTitle', 'Events')}
        description={msg('managedAgents.sessions.nested.eventsDescription', 'Recent session events.')}
        loading={events.loading}
        error={events.error}
        emptyTitle={msg('managedAgents.sessions.nested.noEvents', 'No events yet')}
        columns={[
          managedColumnLabel('Type', msg),
          msg('managedAgents.sessions.inspector.time', 'Time'),
          managedColumnLabel('Payload', msg),
        ]}
        rows={events.data.map((event) => [
          String(event.type || 'event'),
          typeof event.processed_at === 'string' ? relativeTime(event.processed_at, formatters.relativeTime) : '—',
          JSON.stringify(event).slice(0, 90),
        ])}
      />
    </div>
  );
}

export function MemoryStorePanel({
  store,
  workspaceId,
  refreshKey,
  onRefresh,
  variant = 'nested',
  listHref,
}: {
  store: MemoryStoreApiResponse;
  workspaceId: string;
  refreshKey: number;
  onRefresh: () => void;
  variant?: 'nested' | 'page';
  listHref?: string;
}) {
  const { msg } = useI18n();
  const storeLabel = store.name || store.id;
  const formatters = useFormatters();
  const [memories, setMemories] = useState<MemoryBranchState>({ loading: true, error: null, data: [], prefixes: [] });
  const [folderBranches, setFolderBranches] = useState<Record<string, MemoryBranchState>>({});
  const [expandedFolders, setExpandedFolders] = useState<Set<string>>(() => new Set());
  const [treeBusy, setTreeBusy] = useState(false);
  const [selectedMemoryId, setSelectedMemoryId] = useState(() => initialSelectedMemoryId());
  const [viewMode, setViewMode] = useState<MemoryViewMode>('preview');
  const [dialog, setDialog] = useState<{ mode: 'create' | 'edit'; memory?: MemoryApiResponse } | null>(null);
  const addMemoryTriggerRef = useRef<HTMLButtonElement>(null);
  const [confirmAction, setConfirmAction] = useState<{ action: 'delete'; memory: MemoryApiResponse } | null>(null);
  const [fullMemory, setFullMemory] = useState<{
    loading: boolean;
    error: string | null;
    data: MemoryApiResponse | null;
  }>({ loading: false, error: null, data: null });
  const [editingContent, setEditingContent] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    setMemories((current) => ({ ...current, loading: true, error: null }));
    setFolderBranches({});
    setExpandedFolders(new Set());
    void listMemories(store.id, workspaceId)
      .then((page) => active && setMemories(memoryBranchFromPage(page)))
      .catch((error) => active && setMemories({ loading: false, error: errorMessage(error), data: [], prefixes: [] }));
    return () => {
      active = false;
    };
  }, [refreshKey, store.id, workspaceId]);

  const memoryRows = useMemo(() => sortMemoryRows(memories.data), [memories.data]);
  const rootSelectableMemories = useMemo(() => memoryRows.filter((memory) => memory.type === 'memory'), [memoryRows]);
  const loadedMemoryRows = useMemo(
    () => loadedMemoryRowsFromBranches(memoryRows, folderBranches),
    [folderBranches, memoryRows],
  );
  const folderPaths = useMemo(
    () => memoryFolderPathsFromBranches(memoryRows, folderBranches),
    [folderBranches, memoryRows],
  );
  const allFoldersExpanded = folderPaths.length > 0 && folderPaths.every((path) => expandedFolders.has(path));
  const treeNodes = useMemo(
    () => buildMemoryTreeNodes(memoryRows, expandedFolders, folderBranches),
    [expandedFolders, folderBranches, memoryRows],
  );
  const selectedMemoryFromTree = selectedMemoryId
    ? (loadedMemoryRows.find((memory) => memory.id === selectedMemoryId) ?? null)
    : (rootSelectableMemories[0] ?? null);
  const selectedMemorySummary =
    selectedMemoryFromTree ?? (selectedMemoryId && fullMemory.data?.id === selectedMemoryId ? fullMemory.data : null);
  const selectedMemory =
    selectedMemorySummary && fullMemory.data?.id === selectedMemorySummary.id
      ? { ...selectedMemorySummary, ...fullMemory.data }
      : selectedMemorySummary;

  useEffect(() => {
    if (memories.loading || selectedMemoryId || !rootSelectableMemories.length) {
      return;
    }
    setSelectedMemoryId(rootSelectableMemories[0].id);
  }, [memories.loading, rootSelectableMemories, selectedMemoryId]);

  useEffect(() => {
    setEditingContent(null);
  }, [selectedMemorySummary?.id]);

  useEffect(() => {
    const memoryId = selectedMemoryId ?? selectedMemoryFromTree?.id ?? null;
    if (!memoryId) {
      setFullMemory({ loading: false, error: null, data: null });
      return;
    }
    if (selectedMemoryFromTree?.id === memoryId && typeof selectedMemoryFromTree.content === 'string') {
      setFullMemory({ loading: false, error: null, data: selectedMemoryFromTree });
      return;
    }
    let active = true;
    setFullMemory({ loading: true, error: null, data: null });
    void retrieveMemory(store.id, memoryId, workspaceId)
      .then((memory) => active && setFullMemory({ loading: false, error: null, data: memory }))
      .catch((error) => active && setFullMemory({ loading: false, error: errorMessage(error), data: null }));
    return () => {
      active = false;
    };
  }, [selectedMemoryFromTree?.content, selectedMemoryFromTree?.id, selectedMemoryId, store.id, workspaceId]);

  const loadFolderBranch = async (folderPath: string) => {
    const normalizedPath = normalizeMemoryFolderPath(folderPath);
    setFolderBranches((current) => ({
      ...current,
      [normalizedPath]: { ...(current[normalizedPath] ?? { data: [], prefixes: [] }), loading: true, error: null },
    }));
    try {
      const page = await listMemories(store.id, workspaceId, normalizedPath);
      const branch = memoryBranchFromPage(page);
      setFolderBranches((current) => ({ ...current, [normalizedPath]: branch }));
      return branch;
    } catch (error) {
      const branch = { loading: false, error: errorMessage(error), data: [], prefixes: [] };
      setFolderBranches((current) => ({ ...current, [normalizedPath]: branch }));
      return branch;
    }
  };

  const toggleFolder = (folderPath: string) => {
    const normalizedPath = normalizeMemoryFolderPath(folderPath);
    if (expandedFolders.has(normalizedPath)) {
      setExpandedFolders((current) => {
        const next = new Set(current);
        next.delete(normalizedPath);
        return next;
      });
      return;
    }
    setExpandedFolders((current) => new Set(current).add(normalizedPath));
    if (!folderBranches[normalizedPath] || folderBranches[normalizedPath].error) {
      void loadFolderBranch(normalizedPath);
    }
  };

  const toggleAllFolders = async () => {
    if (!folderPaths.length || treeBusy) {
      return;
    }
    if (allFoldersExpanded) {
      setExpandedFolders(new Set());
      return;
    }
    setTreeBusy(true);
    const visited = new Set<string>();
    const nextExpanded = new Set(expandedFolders);
    const branchCache = new Map(Object.entries(folderBranches));
    const queue = memoryFolderPathsFromRows(memoryRows);
    try {
      while (queue.length && visited.size < 100) {
        const folderPath = queue.shift();
        if (!folderPath || visited.has(folderPath)) {
          continue;
        }
        visited.add(folderPath);
        nextExpanded.add(folderPath);
        setExpandedFolders(new Set(nextExpanded));
        let branch = branchCache.get(folderPath);
        if (!branch || branch.error) {
          branch = await loadFolderBranch(folderPath);
          branchCache.set(folderPath, branch);
        }
        for (const childPath of memoryFolderPathsFromRows(branch.data)) {
          if (!visited.has(childPath)) {
            queue.push(childPath);
          }
        }
      }
      setExpandedFolders(nextExpanded);
    } finally {
      setTreeBusy(false);
    }
  };

  const submit = async (values: MemoryFormValues, memory?: MemoryApiResponse) => {
    const isUpdate = Boolean(memory);
    const updated = memory
      ? await updateMemory(store.id, memory.id, values, workspaceId, memory.content_sha256)
      : await createMemory(store.id, values, workspaceId);
    setMemories((current) => upsertMemoryInBranch(current, updated, '/'));
    setFolderBranches((current) => upsertMemoryInBranches(current, updated));
    setFullMemory({ loading: false, error: null, data: updated });
    setSelectedMemoryId(updated.id);
    updateMemoryQueryParam(updated.id);
    setDialog(null);
    setEditingContent(null);
    if (!isUpdate) {
      onRefresh();
    }
  };

  const saveInlineEdit = async () => {
    if (!selectedMemory || editingContent === null) {
      return;
    }
    setBusyId(selectedMemory.id);
    try {
      await submit({ path: selectedMemory.path, content: editingContent }, selectedMemory);
    } catch (error) {
      setMemories((current) => ({ ...current, error: errorMessage(error) }));
    } finally {
      setBusyId(null);
    }
  };

  const downloadSelectedMemory = async () => {
    if (!selectedMemory) {
      return;
    }
    setBusyId(selectedMemory.id);
    try {
      const memory =
        typeof selectedMemory.content === 'string'
          ? selectedMemory
          : await retrieveMemory(store.id, selectedMemory.id, workspaceId);
      setFullMemory({ loading: false, error: null, data: memory });
      downloadTextFile(memoryFileName(memory.path), memory.content ?? '');
    } catch (error) {
      setMemories((current) => ({ ...current, error: errorMessage(error) }));
    } finally {
      setBusyId(null);
    }
  };

  const remove = async (memory: MemoryApiResponse) => {
    setBusyId(memory.id);
    try {
      await deleteMemory(store.id, memory.id, workspaceId);
      setMemories((current) => ({ ...current, data: current.data.filter((item) => item.id !== memory.id) }));
      setFolderBranches((current) => removeMemoryFromBranches(current, memory.id));
      setSelectedMemoryId((current) => (current === memory.id ? null : current));
      updateMemoryQueryParam(null);
      setConfirmAction(null);
      onRefresh();
    } catch (error) {
      setMemories((current) => ({ ...current, error: errorMessage(error) }));
      setConfirmAction(null);
    } finally {
      setBusyId(null);
    }
  };

  const addMemoryButton = (
    <Button ref={addMemoryTriggerRef} type="button" size="lg" onClick={() => setDialog({ mode: 'create' })}>
      <Plus className="size-4" aria-hidden />
      {msg('managedAgents.memoryStores.memoryDialog.add', 'Add memory')}
    </Button>
  );

  const storeCopyButton = (
    <Button
      type="button"
      variant="outline"
      size="xs"
      className="max-w-[260px] font-mono text-xs text-foreground"
      aria-label={msg('managedAgents.common.copyIdValue', 'Copy {id}', { id: store.id })}
      onClick={() => void copyText(store.id)}
    >
      <Copy className="size-3.5" aria-hidden />
      <span className="truncate">{compactEntityId(store.id)}</span>
    </Button>
  );

  return (
    <>
      {confirmAction ? (
        <ConfirmEntityDialog
          action={confirmAction.action}
          section="memory-stores"
          entity={confirmAction.memory}
          labelOverride={msg('managedAgents.memoryStores.memoryKind', 'memory')}
          busy={busyId === confirmAction.memory.id}
          onCancel={() => {
            if (!busyId) {
              setConfirmAction(null);
            }
          }}
          onConfirm={() => {
            void remove(confirmAction.memory);
          }}
        />
      ) : null}
      {variant === 'page' ? (
        <>
          <ManagedDetailBreadcrumb
            listHref={listHref ?? managedEntityListHref(workspaceId, 'memory-stores')}
            listLabel={msg('managedAgents.memoryStores.title', 'Memory stores')}
            currentLabel={storeLabel}
            className="mb-5"
          />

          <header className="mb-4 flex flex-wrap items-start justify-between gap-4">
            <div className="min-w-0 flex-1 basis-64">
              <h1 className="truncate text-2xl font-semibold leading-8 text-foreground" title={storeLabel}>
                {storeLabel}
              </h1>
              <div className="mt-3">
                <StatusPill tone={statusPillTone('memory-stores', store)}>
                  {localizedEntityStatusLabel('memory-stores', store, msg)}
                </StatusPill>
              </div>
            </div>
            {addMemoryButton}
          </header>

          {store.description ? (
            <p className="mb-3 max-w-[760px] text-sm leading-5 text-muted-foreground [overflow-wrap:anywhere]">
              {store.description}
            </p>
          ) : null}
          <div className="mb-6 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
            {storeCopyButton}
            <span>
              {msg('managedAgents.common.createdAt', 'Created {date}', {
                date: relativeTime(store.created_at, formatters.relativeTime),
              })}
            </span>
          </div>
        </>
      ) : (
        <section className="mb-7">
          <div className="mb-4 flex flex-wrap items-start justify-between gap-4">
            <div className="min-w-0 flex-1 basis-64">
              {store.description ? (
                <p className="max-w-[760px] text-sm leading-5 text-muted-foreground [overflow-wrap:anywhere]">
                  {store.description}
                </p>
              ) : null}
              <div className="mt-3 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
                {storeCopyButton}
                <span>
                  {msg('managedAgents.common.createdAt', 'Created {date}', {
                    date: relativeTime(store.created_at, formatters.relativeTime),
                  })}
                </span>
              </div>
            </div>
            {addMemoryButton}
          </div>
        </section>
      )}

      {memories.error ? (
        <Alert variant="destructive" className="mb-4 max-w-xl [overflow-wrap:anywhere]">
          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
          <AlertDescription>
            <p>{memories.error}</p>
            <Button type="button" variant="outline" size="sm" className="mt-2" onClick={onRefresh}>
              {msg('common.retry', 'Retry')}
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}

      {!memories.error ? (
        <Card className="overflow-hidden py-0">
          <CardContent className="grid min-h-[520px] grid-cols-[minmax(0,1fr)] p-0 lg:grid-cols-[280px_minmax(0,1fr)]">
            <aside className="min-w-0 border-b-[0.5px] border-border bg-card-raised lg:border-b-0 lg:border-r-[0.5px]">
              <div className="flex h-12 items-center justify-between gap-3 border-b-[0.5px] border-border px-4 text-sm font-semibold text-foreground">
                <span>{msg('managedAgents.memoryStores.memories', 'Memories')}</span>
                {folderPaths.length ? (
                  <Button
                    type="button"
                    aria-label={
                      allFoldersExpanded
                        ? msg('managedAgents.memoryStores.collapseAll', 'Collapse all')
                        : msg('managedAgents.memoryStores.expandAll', 'Expand all')
                    }
                    disabled={treeBusy}
                    variant="ghost"
                    size="icon-sm"
                    className="text-muted-foreground hover:bg-secondary hover:text-foreground disabled:cursor-wait disabled:text-muted-foreground/70"
                    onClick={() => void toggleAllFolders()}
                  >
                    {allFoldersExpanded ? (
                      <ChevronDown className="size-4" aria-hidden />
                    ) : (
                      <ChevronRight className="size-4" aria-hidden />
                    )}
                  </Button>
                ) : null}
              </div>
              {memories.loading ? (
                <div className="px-4 py-8 text-sm text-muted-foreground">
                  {msg('managedAgents.memoryStores.loadingMemories', 'Loading memories...')}
                </div>
              ) : treeNodes.length ? (
                <div className="subtle-scrollbar max-h-[560px] overflow-auto p-2">
                  {treeNodes.map((node) =>
                    node.type === 'folder' ? (
                      <MemoryTreeFolderButton
                        key={`folder:${node.path}`}
                        node={node}
                        onToggle={() => toggleFolder(node.path)}
                      />
                    ) : (
                      <MemoryTreeMemoryButton
                        key={`memory:${node.memory.id}`}
                        node={node}
                        selected={selectedMemory?.id === node.memory.id}
                        onSelect={() => {
                          setSelectedMemoryId(node.memory.id);
                          updateMemoryQueryParam(node.memory.id);
                        }}
                      />
                    ),
                  )}
                </div>
              ) : (
                <div className="px-4 py-10 text-center text-sm text-muted-foreground">
                  {msg('managedAgents.memoryStores.noMemories', 'No memories yet')}
                </div>
              )}
            </aside>

            <div className="min-w-0 bg-card">
              {selectedMemory ? (
                editingContent !== null ? (
                  <>
                    <div className="flex flex-wrap items-start justify-between gap-4 border-b-[0.5px] border-border px-5 py-4">
                      <div className="min-w-0 flex-1 basis-64">
                        <h2
                          className="truncate text-lg font-semibold leading-6 text-foreground"
                          title={selectedMemory.path}
                        >
                          {selectedMemory.path}
                        </h2>
                        <div className="mt-2 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
                          <Button
                            type="button"
                            variant="outline"
                            size="xs"
                            className="max-w-[240px] font-mono text-xs text-foreground"
                            aria-label={msg('managedAgents.common.copyIdValue', 'Copy {id}', {
                              id: selectedMemory.id,
                            })}
                            onClick={() => void copyText(selectedMemory.id)}
                          >
                            <Copy className="size-3.5" aria-hidden />
                            <span className="truncate">{compactEntityId(selectedMemory.id)}</span>
                          </Button>
                          <span>
                            {msg('managedAgents.common.updatedAtDate', 'Updated {date}', {
                              date: relativeTime(
                                selectedMemory.updated_at || selectedMemory.created_at,
                                formatters.relativeTime,
                              ),
                            })}
                          </span>
                          <span>
                            {formatBytes(selectedMemory.content_size_bytes ?? selectedMemory.content?.length ?? 0)}
                          </span>
                        </div>
                      </div>
                      <div className="flex items-center gap-2">
                        <Button type="button" variant="secondary" size="lg" onClick={() => setEditingContent(null)}>
                          <X className="size-4" aria-hidden />
                          {msg('common.cancel', 'Cancel')}
                        </Button>
                        <Button
                          type="button"
                          disabled={busyId === selectedMemory.id}
                          size="lg"
                          onClick={() => void saveInlineEdit()}
                        >
                          {busyId === selectedMemory.id
                            ? msg('common.saving', 'Saving...')
                            : msg('common.save', 'Save')}
                        </Button>
                      </div>
                    </div>

                    <div className="px-5 py-5">
                      {fullMemory.error ? (
                        <Alert variant="destructive" className="mb-4 max-w-xl [overflow-wrap:anywhere]">
                          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
                          <AlertDescription>{fullMemory.error}</AlertDescription>
                        </Alert>
                      ) : null}
                      <Textarea
                        aria-label={msg('managedAgents.memoryStores.memoryDialog.placeholder', 'Memory content')}
                        className="min-h-[320px] resize-y px-4 py-3 font-mono text-sm leading-6"
                        value={editingContent}
                        onChange={(event) => setEditingContent(event.target.value)}
                      />
                      <p className="mt-2 text-right text-xs text-muted-foreground">
                        {formatKilobytes(editingContent.length)} / 100kB
                      </p>
                    </div>
                  </>
                ) : (
                  <Tabs
                    value={viewMode}
                    onValueChange={(nextValue) => setViewMode(nextValue as MemoryViewMode)}
                    className="gap-0"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-4 border-b-[0.5px] border-border px-5 py-4">
                      <div className="min-w-0 flex-1 basis-64">
                        <h2
                          className="truncate text-lg font-semibold leading-6 text-foreground"
                          title={selectedMemory.path}
                        >
                          {selectedMemory.path}
                        </h2>
                        <div className="mt-2 flex flex-wrap items-center gap-3 text-sm text-muted-foreground">
                          <Button
                            type="button"
                            variant="outline"
                            size="xs"
                            className="max-w-[240px] font-mono text-xs text-foreground"
                            aria-label={msg('managedAgents.common.copyIdValue', 'Copy {id}', {
                              id: selectedMemory.id,
                            })}
                            onClick={() => void copyText(selectedMemory.id)}
                          >
                            <Copy className="size-3.5" aria-hidden />
                            <span className="truncate">{compactEntityId(selectedMemory.id)}</span>
                          </Button>
                          <span>
                            {msg('managedAgents.common.updatedAtDate', 'Updated {date}', {
                              date: relativeTime(
                                selectedMemory.updated_at || selectedMemory.created_at,
                                formatters.relativeTime,
                              ),
                            })}
                          </span>
                          <span>
                            {formatBytes(selectedMemory.content_size_bytes ?? selectedMemory.content?.length ?? 0)}
                          </span>
                        </div>
                      </div>
                      <div className="flex items-center gap-2">
                        <TabsList aria-label={msg('managedAgents.memoryStores.viewMode', 'View mode')} className="h-9">
                          <TabsTrigger value="preview" className="gap-1.5 px-3">
                            <Eye className="size-4" aria-hidden />
                            {msg('managedAgents.memoryStores.preview', 'Preview')}
                          </TabsTrigger>
                          <TabsTrigger value="source" className="gap-1.5 px-3">
                            <Code2 className="size-4" aria-hidden />
                            {msg('managedAgents.memoryStores.source', 'Source')}
                          </TabsTrigger>
                        </TabsList>
                        <DropdownMenu>
                          <DropdownMenuTrigger
                            render={
                              <Button
                                type="button"
                                variant="outline"
                                size="icon-lg"
                                aria-label={msg('managedAgents.common.moreActions', 'More actions')}
                                className="text-foreground"
                              />
                            }
                          >
                            <MoreVertical className="size-4" aria-hidden />
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end" className="w-[164px]">
                            <DropdownMenuItem
                              disabled={busyId === selectedMemory.id}
                              onClick={() => void downloadSelectedMemory()}
                            >
                              <Download className="size-4" aria-hidden />
                              {msg('managedAgents.memoryStores.download', 'Download')}
                            </DropdownMenuItem>
                            <DropdownMenuItem
                              variant="destructive"
                              disabled={busyId === selectedMemory.id}
                              onClick={() => setConfirmAction({ action: 'delete', memory: selectedMemory })}
                            >
                              <X className="size-4" aria-hidden />
                              {msg('common.delete', 'Delete')}
                            </DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                        <Button
                          type="button"
                          variant="secondary"
                          size="lg"
                          onClick={() => setEditingContent(selectedMemory.content ?? '')}
                        >
                          <Pencil className="size-4" aria-hidden />
                          {msg('common.edit', 'Edit')}
                        </Button>
                      </div>
                    </div>

                    <div className="px-5 py-5">
                      {fullMemory.error ? (
                        <Alert variant="destructive" className="mb-4 max-w-xl [overflow-wrap:anywhere]">
                          <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden />
                          <AlertDescription>{fullMemory.error}</AlertDescription>
                        </Alert>
                      ) : null}
                      {fullMemory.loading ? (
                        <Card size="sm">
                          <CardContent className="px-4 py-12 text-center text-sm text-muted-foreground">
                            {msg('managedAgents.memoryStores.loadingMemory', 'Loading memory...')}
                          </CardContent>
                        </Card>
                      ) : viewMode === 'preview' ? (
                        <TabsContent value="preview" className="mt-0">
                          <div className="max-h-[460px] overflow-auto whitespace-pre-wrap break-words text-sm leading-6 text-foreground">
                            {memoryPreviewContent(selectedMemory, msg)}
                          </div>
                        </TabsContent>
                      ) : (
                        <TabsContent value="source" className="mt-0">
                          <pre className="max-h-[460px] overflow-auto whitespace-pre-wrap break-words font-mono text-sm leading-6 text-foreground">
                            {selectedMemory.content || ''}
                          </pre>
                        </TabsContent>
                      )}
                    </div>
                  </Tabs>
                )
              ) : (
                <div className="grid min-h-[520px] place-items-center px-6 text-center text-sm text-muted-foreground">
                  <div>
                    <Database className="mx-auto mb-3 size-8 text-muted-foreground/70" aria-hidden />
                    <div className="font-semibold text-foreground">
                      {msg('managedAgents.memoryStores.selectMemory', 'Select a memory')}
                    </div>
                    <p className="mt-1 max-w-[300px]">
                      {msg(
                        'managedAgents.memoryStores.selectMemoryBody',
                        'Choose a file from the tree to view its contents.',
                      )}
                    </p>
                  </div>
                </div>
              )}
            </div>
          </CardContent>
        </Card>
      ) : null}

      {dialog ? (
        <MemoryDialog
          memory={dialog.memory}
          returnFocus={addMemoryTriggerRef}
          onClose={() => setDialog(null)}
          onSubmit={(values) => submit(values, dialog.memory)}
        />
      ) : null}
    </>
  );
}

export function MemoryTreeFolderButton({
  node,
  onToggle,
}: {
  node: Extract<MemoryTreeNode, { type: 'folder' }>;
  onToggle: () => void;
}) {
  const { msg } = useI18n();
  return (
    <Button
      type="button"
      variant="ghost"
      title={node.path}
      aria-expanded={node.expanded}
      aria-label={
        node.expanded
          ? msg('managedAgents.memoryStores.collapseFolder', 'Collapse folder {name}', { name: node.label })
          : msg('managedAgents.memoryStores.expandFolder', 'Expand folder {name}', { name: node.label })
      }
      className={clsx(
        'mb-1 h-auto w-full min-w-0 justify-start gap-2 rounded-md py-1.5 pr-2 text-left text-sm text-foreground hover:bg-accent',
        node.error && 'text-destructive',
      )}
      style={{ paddingLeft: `${8 + node.depth * 18}px` }}
      onClick={onToggle}
    >
      {node.expanded ? (
        <ChevronDown className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      ) : (
        <ChevronRight className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      )}
      {node.expanded ? (
        <FolderOpen className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      ) : (
        <Folder className="size-4 shrink-0 text-muted-foreground" aria-hidden />
      )}
      <span className="truncate">{node.label}</span>
      {node.loading ? (
        <Loader2 className="ml-auto size-3.5 shrink-0 animate-spin text-muted-foreground/70" aria-hidden />
      ) : null}
    </Button>
  );
}

export function MemoryTreeMemoryButton({
  node,
  selected,
  onSelect,
}: {
  node: Extract<MemoryTreeNode, { type: 'memory' }>;
  selected: boolean;
  onSelect: () => void;
}) {
  const size = formatBytes(node.memory.content_size_bytes ?? node.memory.content?.length ?? 0);
  return (
    <Button
      type="button"
      variant="ghost"
      title={node.memory.path}
      className={clsx(
        'mb-1 h-auto w-full min-w-0 justify-between gap-3 rounded-md py-2 pr-2 text-left text-sm',
        selected ? 'bg-accent text-foreground hover:bg-accent' : 'text-foreground hover:bg-accent',
      )}
      style={{ paddingLeft: `${28 + node.depth * 18}px` }}
      onClick={onSelect}
    >
      <span className="flex min-w-0 items-center gap-2">
        <FileText className="size-4 shrink-0 text-muted-foreground" aria-hidden />
        <span className="truncate">{node.label}</span>
      </span>
      <span className="shrink-0 text-xs text-muted-foreground">{size}</span>
    </Button>
  );
}
