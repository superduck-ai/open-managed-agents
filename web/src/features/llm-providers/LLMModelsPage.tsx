import { productIcons } from '@/shared/icons/product-icons';
import { quickstartModelSetupReturn } from '../../shared/workspaces/model-setup-navigation';
import { listCreateAgentModels } from '../managed-agents/agents/create-dialog-api';
import type { APIBackend } from './api';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { AlertCircle, Plus } from 'lucide-react';
import type { ApiError } from '../../shared/api/client';
import { useAuth } from '../../shared/auth/context';
import { useI18n } from '../../shared/i18n';
import { useWorkspace } from '../../shared/workspaces/context';
import { AccessDenied } from '../../shared/ui/access-denied';
import { Alert, AlertDescription } from '../../shared/ui/alert';
import { Badge } from '../../shared/ui/badge';
import { Button } from '../../shared/ui/button';
import { Empty, EmptyContent, EmptyHeader, EmptyMedia, EmptyTitle } from '../../shared/ui/empty';
import { Skeleton } from '../../shared/ui/skeleton';
import { ResourcePageHeader } from '../../shared/ui/resource-page-header';
import { toast } from '../../shared/ui/sonner';
import {
  deleteOrganizationLLMProvider,
  listOrganizationLLMProviders,
  previewOrganizationProviderModels,
  previewSavedProviderModels,
  syncOrganizationLLMProvider,
  persistOrganizationLLMProvider,
  listProviderPresets,
  listModelCapabilities,
  type LLMProvider,
  type LLMProviderInput,
} from './api';
import { MAX_PROVIDER_MODELS, catalogModels, readableError, type CatalogModel } from './catalog';
import { ModelCatalog } from './ModelCatalog';
import { ProviderDeleteDialog } from './ProviderDeleteDialog';
import { ProviderFormDialog, type ProviderEditorTab } from './ProviderFormDialog';
import { ProviderSyncDialog } from './ProviderSyncDialog';

export function LLMModelsPage() {
  const { orgUuid } = useWorkspace();
  return <OrganizationModelsPage key={orgUuid} />;
}

function upsertProviderCache(current: LLMProvider[] | undefined, saved: LLMProvider): LLMProvider[] | undefined {
  if (!current) return current;
  const exists = current.some((item) => item.id === saved.id);
  return exists ? current.map((item) => (item.id === saved.id ? saved : item)) : [...current, saved];
}

function OrganizationModelsPage() {
  const { csrfToken } = useAuth();
  const { msg } = useI18n();
  const queryClient = useQueryClient();
  const { orgUuid, activeWorkspaceId: workspaceId } = useWorkspace();
  const canCreate = Boolean(orgUuid);
  const [editing, setEditing] = useState<LLMProvider | null>(null);
  const [formInitialTab, setFormInitialTab] = useState<ProviderEditorTab>('connection');
  const [formOpen, setFormOpen] = useState(false);
  const [formError, setFormError] = useState('');
  const refreshAfterSaveRef = useRef(false);
  const mountedRef = useRef(true);
  const quickstartReturnVersion = useRef(0);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);
  useEffect(
    () => () => {
      quickstartReturnVersion.current++;
    },
    [workspaceId],
  );
  const [deleting, setDeleting] = useState<LLMProvider | null>(null);
  const [syncing, setSyncing] = useState<LLMProvider | null>(null);
  const [query, setQuery] = useState('');
  const organizationKey = useMemo(() => ['console', 'llm-providers', 'organization', orgUuid] as const, [orgUuid]);

  const organizationQuery = useQuery({
    queryKey: organizationKey,
    queryFn: () => listOrganizationLLMProviders(orgUuid ?? ''),
    enabled: Boolean(orgUuid),
    retry: false,
  });
  const presetsKey = ['console', 'llm-provider-presets', orgUuid];
  const presetsQuery = useQuery({
    queryKey: presetsKey,
    queryFn: () => listProviderPresets(orgUuid ?? ''),
    enabled: canCreate && formOpen && !editing,
    retry: false,
  });
  const capabilitiesQuery = useQuery({
    queryKey: ['console', 'llm-model-capabilities', orgUuid],
    queryFn: () => listModelCapabilities(orgUuid ?? ''),
    enabled: Boolean(orgUuid) && formOpen,
    retry: false,
  });
  const providers = organizationQuery.data ?? [];
  const providersError = organizationQuery.error;
  const catalogAccessDenied = isCatalogAccessDenied(providersError);
  const catalog = catalogModels(providers);

  const invalidateCatalog = async () => {
    await queryClient.invalidateQueries({ queryKey: organizationKey });
  };

  const discoverModels = useCallback(
    async (baseUrl: string, apiKey: string, apiBackend: APIBackend, provider?: LLMProvider) => {
      if (!orgUuid) {
        throw new Error(msg('llmModels.noOrganization', 'No organization is available.'));
      }
      if (provider && !provider.can_manage)
        throw new Error(
          msg('llmModels.manageDenied', 'Only the creator or an organization administrator can manage this provider.'),
        );
      if (!apiKey && provider)
        return (await previewSavedProviderModels(orgUuid, provider, csrfToken)).models.map((model) => model.id);
      const input = { base_url: baseUrl, api_key: apiKey, api_backend: apiBackend };
      const preview = await previewOrganizationProviderModels(orgUuid, input, csrfToken);
      return preview.models.map((model) => model.id);
    },
    [csrfToken, msg, orgUuid],
  );

  const saveMutation = useMutation({
    mutationFn: async (input: LLMProviderInput) => {
      if (!orgUuid) {
        throw new Error(msg('llmModels.noOrganization', 'No organization is available.'));
      }
      return persistOrganizationLLMProvider(orgUuid, editing, input, csrfToken);
    },
  });

  const deleteMutation = useMutation({
    mutationFn: (provider: LLMProvider) => deleteOrganizationLLMProvider(orgUuid ?? '', provider.id, csrfToken),
    onSuccess: async (_data, provider) => {
      await queryClient.cancelQueries({ queryKey: organizationKey, exact: true });
      queryClient.setQueryData<LLMProvider[]>(organizationKey, (current) =>
        current ? current.filter((item) => item.id !== provider.id) : current,
      );
      if (mountedRef.current) setDeleting(null);
      await invalidateCatalog();
    },
  });

  const syncMutation = useMutation({
    mutationFn: async (provider: LLMProvider) => {
      if (!orgUuid) {
        throw new Error(msg('llmModels.noOrganization', 'No organization is available.'));
      }
      const beforeIds = new Set(provider.models.map((model) => model.id));
      const updated = await syncOrganizationLLMProvider(orgUuid, provider.id, csrfToken);
      const added = updated.models.filter((model) => !beforeIds.has(model.id)).length;
      return { provider, updated, added, wasFull: beforeIds.size >= MAX_PROVIDER_MODELS };
    },
    onSuccess: async ({ provider, updated, added, wasFull }) => {
      await queryClient.cancelQueries({ queryKey: organizationKey, exact: true });
      queryClient.setQueryData<LLMProvider[]>(organizationKey, (current) => upsertProviderCache(current, updated));
      if (mountedRef.current) {
        setSyncing(null);
        notifySyncOutcome(provider.id, provider.name, updated.models.length, added, wasFull, msg);
      }
      await invalidateCatalog();
    },
  });

  const closeForm = () => {
    setFormOpen(false);
    setEditing(null);
    setFormInitialTab('connection');
    setFormError('');
    saveMutation.reset();
    if (refreshAfterSaveRef.current) {
      refreshAfterSaveRef.current = false;
      void invalidateCatalog();
      const returnTo = quickstartModelSetupReturn(window.location.search, workspaceId);
      if (returnTo) {
        const setupHref = window.location.href;
        const version = quickstartReturnVersion.current;
        void listCreateAgentModels(workspaceId)
          .then((models) => {
            if (models.length > 0 && version === quickstartReturnVersion.current && window.location.href === setupHref)
              window.location.assign(returnTo);
          })
          .catch(() => undefined);
      }
    }
  };

  const openForm = (provider: LLMProvider | null, initialTab: ProviderEditorTab = 'connection') => {
    quickstartReturnVersion.current++;
    setEditing(provider);
    setFormInitialTab(initialTab);
    setFormError('');
    setFormOpen(true);
  };
  const openCreate = () => openForm(null, 'connection');

  const submitForm = async (input: LLMProviderInput) => {
    try {
      const saved = await saveMutation.mutateAsync(input);
      await queryClient.cancelQueries({ queryKey: organizationKey, exact: true });
      queryClient.setQueryData<LLMProvider[]>(organizationKey, (current) => upsertProviderCache(current, saved));
      refreshAfterSaveRef.current = true;
      return true;
    } catch (error) {
      setFormError(readableError(error, msg));
      return false;
    }
  };

  return (
    <section className="w-full max-w-none" data-testid="llm-models-page">
      <CatalogHeader
        modelCount={catalog.length}
        providerCount={providers.length}
        canCreate={canCreate}
        accessDenied={catalogAccessDenied}
        onCreate={openCreate}
      />

      <CatalogBody
        canCreate={canCreate}
        providers={providers}
        catalog={catalog}
        query={query}
        isLoading={organizationQuery.isLoading}
        providersError={providersError}
        isRefreshing={organizationQuery.isFetching}
        onRetry={() => void invalidateCatalog()}
        onOpenCreate={openCreate}
        onQueryChange={setQuery}
        onRefresh={() => void invalidateCatalog()}
        onEditProvider={openForm}
        onSyncProvider={(provider) => {
          syncMutation.reset();
          setSyncing(provider);
        }}
        onDeleteProvider={(provider) => {
          deleteMutation.reset();
          setDeleting(provider);
        }}
      />

      {formOpen ? (
        <ProviderFormDialog
          presetCatalog={presetsQuery.data}
          modelCapabilities={capabilitiesQuery.data?.models}
          presetError={presetsQuery.error ? readableError(presetsQuery.error, msg) : undefined}
          onReloadPresets={() => void presetsQuery.refetch()}
          provider={editing}
          initialTab={formInitialTab}
          error={formError}
          isPending={saveMutation.isPending}
          onClose={closeForm}
          onSubmit={submitForm}
          onDiscoverModels={discoverModels}
        />
      ) : null}
      <ProviderSyncDialog
        provider={syncing}
        error={syncMutation.isError ? readableError(syncMutation.error, msg) : ''}
        isPending={syncMutation.isPending}
        onClose={() => {
          setSyncing(null);
          syncMutation.reset();
        }}
        onConfirm={(provider) => syncMutation.mutate(provider)}
      />
      <ProviderDeleteDialog
        provider={deleting}
        error={deleteMutation.isError ? readableError(deleteMutation.error, msg) : ''}
        isPending={deleteMutation.isPending}
        onClose={() => {
          setDeleting(null);
          deleteMutation.reset();
        }}
        onConfirm={(provider) => deleteMutation.mutate(provider)}
      />
    </section>
  );
}

function notifySyncOutcome(
  providerId: string,
  providerName: string,
  totalModels: number,
  added: number,
  wasFull: boolean,
  msg: ReturnType<typeof useI18n>['msg'],
) {
  const id = `llm-models-sync-${providerId}`;
  if (added === 0 && (wasFull || totalModels >= MAX_PROVIDER_MODELS)) {
    toast.info(
      msg('llmModels.syncAlreadyFull', 'Synced {provider}: already at 100-model limit; no models added.', {
        provider: providerName,
      }),
      { id },
    );
    return;
  }
  if (added === 0) {
    toast.info(
      msg('llmModels.syncNoChanges', 'Synced {provider}: no new upstream models.', { provider: providerName }),
      { id },
    );
    return;
  }
  if (totalModels >= MAX_PROVIDER_MODELS) {
    toast.success(
      msg('llmModels.syncAddedCapped', 'Synced {provider}: added {added} models (reached 100-model limit).', {
        provider: providerName,
        added: String(added),
      }),
      { id },
    );
    return;
  }
  toast.success(
    msg('llmModels.syncAdded', 'Synced {provider}: added {added} models.', {
      provider: providerName,
      added: String(added),
    }),
    { id },
  );
}

function CatalogHeader({
  modelCount,
  providerCount,
  canCreate,
  accessDenied,
  onCreate,
}: {
  modelCount: number;
  providerCount: number;
  canCreate: boolean;
  accessDenied: boolean;
  onCreate: () => void;
}) {
  const { msg } = useI18n();
  return (
    <ResourcePageHeader
      title={msg('llmModels.title', 'LLM models')}
      titleAdornment={modelCount > 0 && !accessDenied ? <Badge variant="secondary">{modelCount}</Badge> : undefined}
      description={msg(
        'llmModels.organizationDescription',
        'Models configured here are shared across this organization’s workspaces.',
      )}
      actions={
        canCreate && providerCount > 0 && !accessDenied ? (
          <Button type="button" size="lg" onClick={onCreate}>
            <Plus className="size-4" aria-hidden />
            {msg('llmModels.addProvider', 'Add provider')}
          </Button>
        ) : undefined
      }
    />
  );
}

function CatalogBody({
  canCreate,
  providers,
  catalog,
  query,
  isLoading,
  providersError,
  isRefreshing,
  onRetry,
  onOpenCreate,
  onQueryChange,
  onRefresh,
  onEditProvider,
  onSyncProvider,
  onDeleteProvider,
}: {
  canCreate: boolean;
  providers: LLMProvider[];
  catalog: CatalogModel[];
  query: string;
  isLoading: boolean;
  providersError: unknown;
  isRefreshing: boolean;
  onRetry: () => void;
  onOpenCreate: () => void;
  onQueryChange: (query: string) => void;
  onRefresh: () => void;
  onEditProvider: (provider: LLMProvider, initialTab?: ProviderEditorTab) => void;
  onSyncProvider: (provider: LLMProvider) => void;
  onDeleteProvider: (provider: LLMProvider) => void;
}) {
  const { msg } = useI18n();
  if (isCatalogAccessDenied(providersError)) {
    return (
      <AccessDenied
        title={msg('llmModels.accessDeniedTitle', 'Access denied')}
        description={msg(
          'llmModels.accessDeniedDescription',
          'You do not have permission to view models in this organization.',
        )}
      />
    );
  }
  if (providersError) {
    return (
      <Alert variant="destructive" className="[overflow-wrap:anywhere]">
        <AlertCircle aria-hidden />
        <AlertDescription>
          <p>{readableError(providersError, msg)}</p>
          <Button type="button" variant="outline" size="sm" className="mt-2" disabled={isRefreshing} onClick={onRetry}>
            {msg('common.retry', 'Retry')}
          </Button>
        </AlertDescription>
      </Alert>
    );
  }
  if (isLoading) {
    return <CatalogSkeleton />;
  }

  return (
    <>
      {providers.length === 0 ? (
        <Empty className="min-h-[320px] border-0">
          <EmptyHeader>
            <EmptyMedia variant="icon">
              <productIcons.models aria-hidden />
            </EmptyMedia>
            <EmptyTitle>{msg('llmModels.catalogEmptyTitle', 'No providers yet')}</EmptyTitle>
          </EmptyHeader>
          {canCreate ? (
            <EmptyContent>
              <Button type="button" onClick={onOpenCreate}>
                {msg('llmModels.addProvider', 'Add provider')}
              </Button>
            </EmptyContent>
          ) : null}
        </Empty>
      ) : (
        <ModelCatalog
          providers={providers}
          models={catalog}
          query={query}
          isRefreshing={isRefreshing}
          onQueryChange={onQueryChange}
          onRefresh={onRefresh}
          onEditProvider={onEditProvider}
          onSyncProvider={onSyncProvider}
          onDeleteProvider={onDeleteProvider}
        />
      )}
    </>
  );
}

function isCatalogAccessDenied(error: unknown) {
  return Boolean(error && typeof error === 'object' && (error as Partial<ApiError>).status === 403);
}

function CatalogSkeleton() {
  return (
    <div className="space-y-4">
      <Skeleton className="h-9 w-full rounded-lg" />
      <div className="space-y-2.5">
        <Skeleton className="h-20 w-full rounded-xl" />
        <Skeleton className="h-20 w-full rounded-xl" />
      </div>
    </div>
  );
}
