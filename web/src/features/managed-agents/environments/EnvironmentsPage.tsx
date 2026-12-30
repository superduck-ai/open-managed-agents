import './styles.css';
import { lazy, Suspense, useState } from 'react';
import { useLocation } from '@tanstack/react-router';
import { cn } from '../../../shared/lib/utils';
import { useI18n } from '../../../shared/i18n';
import { useWorkspace } from '../../../shared/workspaces/context';
import { OptionalLazyBoundary } from '../../../shared/ui/optional-lazy-boundary';
import { Skeleton } from '../../../shared/ui/skeleton';
import { managedEntityListHref, navigateToInternalHref } from '../utils';
import { EnvironmentActionDialog, type EnvironmentActionRequest } from './actions';
import { useEnvironmentRefresh } from './data';
import { EnvironmentList } from './list';

const LazyEnvironmentDetail = lazy(() =>
  import('./EnvironmentDetail').then((module) => ({ default: module.EnvironmentDetail })),
);
const LazyEnvironmentPreview = lazy(() =>
  import('./preview').then((module) => ({ default: module.EnvironmentPreview })),
);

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
        <Suspense fallback={<Skeleton className="h-96 max-w-3xl" />}>
          <LazyEnvironmentDetail workspaceId={workspaceId} id={id} listHref={listHref} onAction={setAction} />
        </Suspense>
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
        <OptionalLazyBoundary>
          <LazyEnvironmentPreview
            id={selectedId}
            ids={previewIds}
            workspaceId={workspaceId}
            onSelect={preview}
            onClose={() => preview()}
            onAction={setAction}
          />
        </OptionalLazyBoundary>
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
