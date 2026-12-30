import { lazy, Suspense, useState, type ReactNode } from 'react';
import { useI18n } from '../../../../shared/i18n';
import { Button } from '../../../../shared/ui/button';
import { ManagedErrorAlert } from '../../components/common';
import { errorMessage } from '../../utils';
import { BuilderEntry } from './BuilderEntry';
import { loadBuilderRuntime, useBuilder } from './useBuilder';

const loadBuilderWorkspace = () => import('./BuilderWorkspace');
const LazyBuilderWorkspace = lazy(() =>
  loadBuilderWorkspace().then((module) => ({ default: module.BuilderWorkspace })),
);

export function prefetchBuilderWorkspace() {
  void loadBuilderWorkspace().catch(() => undefined);
  void loadBuilderRuntime().catch(() => undefined);
}

export function BuilderPage({
  accountId,
  workspaceId,
  orgUuid,
  models,
  ensureModels,
  startHeader,
}: {
  accountId: string;
  workspaceId: string;
  orgUuid: string;
  models: string[];
  ensureModels?: () => Promise<string[]>;
  startHeader?: ReactNode;
}) {
  const { locale } = useI18n();
  const zh = locale === 'zh-CN';
  const [active, setActive] = useState(false);
  const builder = useBuilder({ accountId, workspaceId, orgUuid, models, ensureModels, active });
  if (!active) {
    return (
      <div className="flex min-h-0 flex-1 flex-col gap-[clamp(1rem,3dvh,1.5rem)]">
        <BuilderEntry
          builder={builder}
          startHeader={startHeader}
          onEnter={() => setActive(true)}
          onPrefetchWorkspace={prefetchBuilderWorkspace}
        />
      </div>
    );
  }
  if (builder.catalog.isError && !builder.catalog.data) {
    return (
      <div className="mx-auto max-w-xl space-y-4 py-12">
        <ManagedErrorAlert>{errorMessage(builder.catalog.error)}</ManagedErrorAlert>
        <Button onClick={() => void builder.catalog.refetch()}>{zh ? '重试' : 'Retry'}</Button>
      </div>
    );
  }
  return (
    <Suspense fallback={<section aria-busy="true" className="min-h-96" />}>
      <LazyBuilderWorkspace
        builder={builder}
        workspaceId={workspaceId}
        orgUuid={orgUuid}
        accountId={accountId}
        onBack={() => {
          builder.cancel();
          setActive(false);
        }}
      />
    </Suspense>
  );
}
