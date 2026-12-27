import { documentationHref } from '../../../shared/documentation';
import './styles.css';
import { BookOpen, Cloud, Monitor } from 'lucide-react';
import { useState } from 'react';
import { cn } from '../../../shared/lib/utils';
import { useLocation } from '@tanstack/react-router';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { useWorkspace } from '../../../shared/workspaces/context';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { Badge } from '../../../shared/ui/badge';
import { Skeleton } from '../../../shared/ui/skeleton';
import { Button, ButtonLink } from '../../../shared/ui/button';
import { CopyIdCell } from '../../../shared/ui/data-table-interactions';
import { ManagedDetailBreadcrumb } from '../components/breadcrumbs';
import { managedEntityListHref, navigateToInternalHref, objectRecord } from '../utils';
import { environmentErrorMessage } from '../resources/environment-model';
import { EnvironmentArchivedNotice, EnvironmentWorkPanel } from '../resources/environment-details';
import { EnvironmentActionDialog, EnvironmentActions, type EnvironmentActionRequest } from './actions';
import { EnvironmentHosting, EnvironmentScope } from './common';
import {
  stopEnvironmentTerminalSession,
  useEnvironment,
  useEnvironmentOptions,
  useEnvironmentRefresh,
  useEnvironmentTerminalSession,
  type TerminalSessionMode,
} from './data';
import { EnvironmentForm } from './form';
import { EnvironmentList } from './list';
import { EnvironmentPreview } from './preview';
import { buildSpecKey, useEnvironmentPrebuild } from './prebuild';
import { EnvironmentPrebuildStatus } from './prebuild-status';
import { EnvironmentTerminalDrawer, EnvironmentTerminalTrigger } from './terminal-dialog';
import { environmentDraftKey, environmentFormBody, environmentFormValues } from './model';
import type { EnvironmentApiResponse, EnvironmentEditValues } from '../types';

export function EnvironmentsPage() {
  const { activeWorkspaceId } = useWorkspace();
  const location = useLocation();
  const segment = location.pathname.split('/environments/')[1];
  const id = segment ? decodeURIComponent(segment.split('/')[0]) : undefined;
  const selectedId = new URLSearchParams(location.searchStr).get('environment') || undefined;
  return (
    <EnvironmentPageContent key={activeWorkspaceId} workspaceId={activeWorkspaceId} id={id} selectedId={selectedId} />
  );
}

function EnvironmentPageContent({
  workspaceId,
  id,
  selectedId,
}: {
  workspaceId: string;
  id?: string;
  selectedId?: string;
}) {
  const { msg } = useI18n();
  const [action, setAction] = useState<EnvironmentActionRequest | null>(null);
  const [previewIds, setPreviewIds] = useState<string[]>([]);
  const listHref = managedEntityListHref(workspaceId, 'environments');
  const refresh = useEnvironmentRefresh(workspaceId);
  const preview = (next?: string) =>
    navigateToInternalHref(next ? `${listHref}?environment=${encodeURIComponent(next)}` : listHref);
  return (
    <div data-environment-page className={cn(id && 'environment-page', 'min-w-0 text-foreground [&_svg]:shrink-0')}>
      {id ? (
        <EnvironmentDetail workspaceId={workspaceId} id={id} listHref={listHref} onAction={setAction} />
      ) : (
        <EnvironmentList
          workspaceId={workspaceId}
          selectedId={selectedId}
          listHref={listHref}
          onAction={setAction}
          onPreview={(next, ids) => {
            setPreviewIds(ids);
            preview(next);
          }}
        />
      )}
      {!id && selectedId ? (
        <EnvironmentPreview
          id={selectedId}
          ids={previewIds}
          workspaceId={workspaceId}
          onSelect={preview}
          onClose={() => preview()}
          onAction={setAction}
        />
      ) : null}
      {action ? (
        <EnvironmentActionDialog
          request={action}
          workspaceId={workspaceId}
          onClose={() => setAction(null)}
          onChanged={(ids) => {
            refresh();
            if (action.action === 'delete' && (ids.includes(id || '') || ids.includes(selectedId || '')))
              navigateToInternalHref(listHref);
          }}
        />
      ) : null}
      <span className="sr-only">{msg('managedAgents.environments.title', 'Environments')}</span>
    </div>
  );
}

type TerminalPanelState = {
  mounted: boolean;
  visible: boolean;
  mode: TerminalSessionMode;
  fresh: boolean;
  runId: number;
  startedDraftKey: string;
};

function environmentDraftState(entity: EnvironmentApiResponse | undefined, draft: EnvironmentEditValues | undefined) {
  if (!entity) return { hasUnsavedChanges: false, draftConfig: undefined, currentDraftKey: '' };
  const savedForm = environmentFormValues(entity);
  const currentForm = draft ? { ...savedForm, ...draft } : savedForm;
  const currentDraftKey = environmentDraftKey(currentForm);
  return {
    hasUnsavedChanges: currentDraftKey !== environmentDraftKey(savedForm),
    draftConfig: environmentFormBody(currentForm, entity, savedForm).config as Record<string, unknown>,
    currentDraftKey,
  };
}

function EnvironmentDetail({
  workspaceId,
  id,
  listHref,
  onAction,
}: {
  workspaceId: string;
  id: string;
  listHref: string;
  onAction: (request: EnvironmentActionRequest) => void;
}) {
  const { msg } = useI18n();
  const creating = id === 'new';
  const query = useEnvironment(workspaceId, creating ? undefined : id);
  const refresh = useEnvironmentRefresh(workspaceId);
  const entity = query.data;
  const archived = Boolean(entity?.archived_at || entity?.state === 'archived');
  const terminalEnabled = useEnvironmentOptions(workspaceId).data?.terminal_enabled === true;
  const terminalAvailable = Boolean(entity && !archived && objectRecord(entity.config).type !== 'self_hosted');
  const sessionQuery = useEnvironmentTerminalSession(workspaceId, entity?.id, terminalEnabled && terminalAvailable);
  const [draft, setDraft] = useState<EnvironmentEditValues>();
  const [terminal, setTerminal] = useState<TerminalPanelState>({
    mounted: false,
    visible: false,
    mode: 'template',
    fresh: false,
    runId: 0,
    startedDraftKey: '',
  });
  const { hasUnsavedChanges, draftConfig, currentDraftKey } = environmentDraftState(entity, draft);
  const openTerminal = (mode: TerminalSessionMode, fresh: boolean) => {
    setTerminal((current) => ({
      mounted: true,
      visible: true,
      mode,
      fresh,
      runId: current.runId + 1,
      startedDraftKey: currentDraftKey,
    }));
  };
  const resumeTerminal = () => {
    if (terminal.mounted) {
      setTerminal((current) => ({ ...current, visible: true }));
      return;
    }
    const mode = sessionQuery.data?.mode ?? 'live';
    openTerminal(mode, false);
  };
  const stopTerminal = () => {
    setTerminal((current) => ({ ...current, mounted: false, visible: false }));
    if (entity) {
      void stopEnvironmentTerminalSession(workspaceId, entity.id).finally(() => void sessionQuery.refetch());
    }
  };
  const terminalRunning = terminal.mounted || sessionQuery.data?.active === true;
  const draftChangedSinceStart = Boolean(
    terminal.mounted && terminal.startedDraftKey && terminal.startedDraftKey !== currentDraftKey,
  );
  const label = creating ? msg('environmentPage.newEnvironment', 'New environment') : entity?.name || id;
  return (
    <div className="flex min-h-[calc(100dvh-112px)] flex-col md:min-h-[calc(100dvh-48px)]">
      <ManagedDetailBreadcrumb
        listHref={listHref}
        listLabel={msg('managedAgents.environments.title', 'Environments')}
        currentLabel={label}
        className="-mt-1 mb-6 shrink-0"
      />
      <div className={creating ? 'mx-auto flex w-full max-w-3xl flex-1 flex-col' : 'flex flex-1 flex-col lg:px-6'}>
        <EnvironmentDetailHeading
          creating={creating}
          entity={entity}
          workspaceId={workspaceId}
          draft={draft}
          hasUnsavedChanges={hasUnsavedChanges}
          archived={archived}
          terminalRunning={terminalRunning}
          onResumeTerminal={resumeTerminal}
          onOpenTerminal={openTerminal}
          onStopTerminal={stopTerminal}
          onAction={onAction}
        />
        <EnvironmentDetailBody
          creating={creating}
          entity={entity}
          archived={archived}
          workspaceId={workspaceId}
          listHref={listHref}
          queryError={query.error}
          refreshKey={query.dataUpdatedAt}
          terminal={terminal}
          draftConfig={draftConfig}
          hasUnsavedChanges={hasUnsavedChanges}
          draftChangedSinceStart={draftChangedSinceStart}
          onDraftChange={setDraft}
          onOpenTerminal={openTerminal}
          onMinimizeTerminal={() => setTerminal((current) => ({ ...current, visible: false }))}
          onStopTerminal={stopTerminal}
          onRetry={() => void query.refetch()}
          onSaved={(result) => {
            refresh(result);
            if (creating) navigateToInternalHref(`${listHref}/${encodeURIComponent(result.id)}`);
          }}
        />
      </div>
    </div>
  );
}

function EnvironmentDetailHeading({
  creating,
  entity,
  workspaceId,
  draft,
  hasUnsavedChanges,
  archived,
  terminalRunning,
  onResumeTerminal,
  onOpenTerminal,
  onStopTerminal,
  onAction,
}: {
  creating: boolean;
  entity?: EnvironmentApiResponse;
  workspaceId: string;
  draft?: EnvironmentEditValues;
  hasUnsavedChanges: boolean;
  archived: boolean;
  terminalRunning: boolean;
  onResumeTerminal: () => void;
  onOpenTerminal: (mode: TerminalSessionMode, fresh: boolean) => void;
  onStopTerminal: () => void;
  onAction: (request: EnvironmentActionRequest) => void;
}) {
  const { locale, msg } = useI18n();
  if (creating) {
    return (
      <header className="mb-7 flex shrink-0 items-center justify-between gap-4">
        <h1 className="text-2xl font-medium tracking-tight">
          {msg('managedAgents.environments.create', 'Create environment')}
        </h1>
        <ButtonLink
          variant="ghost"
          size="sm"
          href={documentationHref('environments', locale)}
          target="_blank"
          rel="noreferrer"
        >
          <BookOpen className="size-4" />
          {msg('common.documentation', 'Documentation')}
        </ButtonLink>
      </header>
    );
  }
  if (!entity) return null;
  return (
    <EnvironmentDetailHeader
      entity={entity}
      workspaceId={workspaceId}
      draft={draft}
      hasUnsavedChanges={hasUnsavedChanges}
      archived={archived}
      terminalRunning={terminalRunning}
      onResumeTerminal={onResumeTerminal}
      onOpenTerminal={onOpenTerminal}
      onStopTerminal={onStopTerminal}
      onAction={onAction}
    />
  );
}

function EnvironmentDetailBody({
  creating,
  entity,
  archived,
  workspaceId,
  listHref,
  queryError,
  refreshKey,
  terminal,
  draftConfig,
  hasUnsavedChanges,
  draftChangedSinceStart,
  onDraftChange,
  onOpenTerminal,
  onMinimizeTerminal,
  onStopTerminal,
  onRetry,
  onSaved,
}: {
  creating: boolean;
  entity?: EnvironmentApiResponse;
  archived: boolean;
  workspaceId: string;
  listHref: string;
  queryError: unknown;
  refreshKey: number;
  terminal: TerminalPanelState;
  draftConfig?: Record<string, unknown>;
  hasUnsavedChanges: boolean;
  draftChangedSinceStart: boolean;
  onDraftChange: (values: EnvironmentEditValues) => void;
  onOpenTerminal: (mode: TerminalSessionMode, fresh: boolean) => void;
  onMinimizeTerminal: () => void;
  onStopTerminal: () => void;
  onRetry: () => void;
  onSaved: (result: EnvironmentApiResponse) => void;
}) {
  const { msg } = useI18n();
  if (!creating && !entity) {
    if (!queryError) return <Skeleton className="h-96 max-w-3xl" />;
    return (
      <Alert variant="destructive">
        <AlertDescription>
          {environmentErrorMessage(queryError, 'load', msg)}{' '}
          <Button variant="ghost" size="sm" onClick={onRetry}>
            {msg('common.retry', 'Retry')}
          </Button>
        </AlertDescription>
      </Alert>
    );
  }
  return (
    <>
      {archived ? <EnvironmentArchivedNotice /> : null}
      <EnvironmentForm
        key={entity?.id ?? 'new'}
        entity={entity}
        workspaceId={workspaceId}
        terminalOpen={terminal.mounted && terminal.visible}
        onCancel={() => navigateToInternalHref(listHref)}
        onDraftChange={onDraftChange}
        onTrialDraft={() => onOpenTerminal('live', true)}
        onSaved={onSaved}
      />
      {!creating && entity ? (
        <EnvironmentWorkPanel environment={entity} workspaceId={workspaceId} refreshKey={refreshKey} />
      ) : null}
      {!creating && entity && terminal.mounted ? (
        <EnvironmentTerminalDrawer
          mounted={terminal.mounted}
          visible={terminal.visible}
          mode={terminal.mode}
          fresh={terminal.fresh}
          runId={terminal.runId}
          workspaceId={workspaceId}
          environmentId={entity.id}
          environmentName={entity.name}
          draftConfig={draftConfig}
          hasUnsavedChanges={hasUnsavedChanges}
          draftChangedSinceStart={draftChangedSinceStart}
          onMinimize={onMinimizeTerminal}
          onRerun={(nextMode) => onOpenTerminal(nextMode, true)}
          onStop={onStopTerminal}
        />
      ) : null}
    </>
  );
}

function EnvironmentDetailHeader({
  entity,
  workspaceId,
  draft,
  hasUnsavedChanges,
  archived,
  terminalRunning,
  onResumeTerminal,
  onOpenTerminal,
  onStopTerminal,
  onAction,
}: {
  entity: EnvironmentApiResponse;
  workspaceId: string;
  draft?: EnvironmentEditValues;
  hasUnsavedChanges: boolean;
  archived: boolean;
  terminalRunning: boolean;
  onResumeTerminal: () => void;
  onOpenTerminal: (mode: TerminalSessionMode, fresh: boolean) => void;
  onStopTerminal: () => void;
  onAction: (request: EnvironmentActionRequest) => void;
}) {
  const { msg } = useI18n();
  const format = useFormatters();
  const Icon = objectRecord(entity.config).type === 'self_hosted' ? Monitor : Cloud;
  const saved = environmentFormValues(entity);
  const savedSpecKey = buildSpecKey(saved);
  const prebuild = useEnvironmentPrebuild(workspaceId, entity.id, savedSpecKey).data;
  const preferLive = hasUnsavedChanges || Boolean(savedSpecKey && prebuild && prebuild.state !== 'ready');
  return (
    <header className="mb-6 shrink-0">
      <div className="flex flex-wrap items-center gap-2">
        <Icon className="size-5" strokeWidth={1.5} />
        <h1 className="min-w-0 break-words text-2xl font-medium tracking-tight">{entity.name}</h1>
        <span className="rounded bg-muted px-1.5 py-0.5 text-xs">
          <EnvironmentHosting entity={entity} />
        </span>
        <EnvironmentScope scope={entity.scope} />
        {archived ? <Badge variant="secondary">{msg('common.archived', 'Archived')}</Badge> : null}
        <div className="ml-auto flex items-center gap-1.5">
          <EnvironmentTerminalTrigger
            workspaceId={workspaceId}
            available={!archived && objectRecord(entity.config).type !== 'self_hosted'}
            preferLive={preferLive}
            running={terminalRunning}
            onResume={onResumeTerminal}
            onOpen={onOpenTerminal}
            onStop={onStopTerminal}
          />
          <EnvironmentActions entity={entity} onAction={onAction} />
        </div>
      </div>
      <div className="mt-1 flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
        <CopyIdCell
          value={entity.id}
          ariaLabel={msg('common.copyValue', 'Copy {value}', { value: entity.id })}
          textClassName="font-normal text-muted-foreground"
        />
        <span>
          {msg('environmentPage.lastUpdated', 'Last updated {date}', {
            date: format.date(entity.updated_at, { month: 'short', day: 'numeric' }),
          })}
        </span>
      </div>
      <EnvironmentPrebuildStatus
        entity={entity}
        workspaceId={workspaceId}
        values={draft ?? saved}
        readOnly={archived}
      />
    </header>
  );
}
