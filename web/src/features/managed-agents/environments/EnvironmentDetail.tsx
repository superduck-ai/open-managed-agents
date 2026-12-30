import { documentationHref } from '../../../shared/documentation';
import { BookOpen, Cloud, Monitor } from 'lucide-react';
import { useFormatters, useI18n } from '../../../shared/i18n';
import { Alert, AlertDescription } from '../../../shared/ui/alert';
import { Badge } from '../../../shared/ui/badge';
import { Button, ButtonLink } from '../../../shared/ui/button';
import { CopyIdCell } from '../../../shared/ui/data-table-interactions';
import { Skeleton } from '../../../shared/ui/skeleton';
import { ManagedDetailBreadcrumb } from '../components/breadcrumbs';
import { EnvironmentArchivedNotice, EnvironmentWorkPanel } from '../resources/environment-details';
import { environmentErrorMessage } from '../resources/environment-model';
import type { EnvironmentApiResponse } from '../types';
import { navigateToInternalHref, objectRecord } from '../utils';
import { EnvironmentActions, type EnvironmentActionRequest } from './actions';
import { EnvironmentHosting, EnvironmentScope } from './common';
import { useEnvironment, useEnvironmentRefresh } from './data';
import { EnvironmentForm } from './form';

export function EnvironmentDetail({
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
  const { locale, msg } = useI18n();
  const creating = id === 'new';
  const query = useEnvironment(workspaceId, creating ? undefined : id);
  const refresh = useEnvironmentRefresh(workspaceId);
  const entity = query.data;
  const archived = Boolean(entity?.archived_at || entity?.state === 'archived');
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
        {creating ? (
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
        ) : entity ? (
          <EnvironmentDetailHeader entity={entity} archived={archived} onAction={onAction} />
        ) : null}
        {creating || entity ? (
          <>
            {archived ? <EnvironmentArchivedNotice /> : null}
            <EnvironmentForm
              key={entity?.id ?? 'new'}
              entity={entity}
              workspaceId={workspaceId}
              onCancel={() => navigateToInternalHref(listHref)}
              onSaved={(result) => {
                refresh(result);
                if (creating) navigateToInternalHref(`${listHref}/${encodeURIComponent(result.id)}`);
              }}
            />
            {!creating && entity ? (
              <EnvironmentWorkPanel environment={entity} workspaceId={workspaceId} refreshKey={query.dataUpdatedAt} />
            ) : null}
          </>
        ) : query.error ? (
          <Alert variant="destructive">
            <AlertDescription>
              {environmentErrorMessage(query.error, 'load', msg)}{' '}
              <Button variant="ghost" size="sm" onClick={() => void query.refetch()}>
                {msg('common.retry', 'Retry')}
              </Button>
            </AlertDescription>
          </Alert>
        ) : (
          <Skeleton className="h-96 max-w-3xl" />
        )}
      </div>
    </div>
  );
}

function EnvironmentDetailHeader({
  entity,
  archived,
  onAction,
}: {
  entity: EnvironmentApiResponse;
  archived: boolean;
  onAction: (request: EnvironmentActionRequest) => void;
}) {
  const { msg } = useI18n();
  const format = useFormatters();
  const Icon = objectRecord(entity.config).type === 'self_hosted' ? Monitor : Cloud;
  return (
    <header className="mb-4 shrink-0">
      <div className="flex flex-wrap items-center gap-2">
        <Icon className="size-5" strokeWidth={1.5} />
        <h1 className="min-w-0 break-words text-2xl font-medium tracking-tight">{entity.name}</h1>
        <span className="rounded bg-muted px-1.5 py-0.5 text-xs">
          <EnvironmentHosting entity={entity} />
        </span>
        <EnvironmentScope scope={entity.scope} />
        {archived ? <Badge variant="secondary">{msg('common.archived', 'Archived')}</Badge> : null}
        <div className="ml-auto">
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
    </header>
  );
}
