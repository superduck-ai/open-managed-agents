import { useEffect } from 'react';
import { Brain } from 'lucide-react';
import { lazyRoute } from '../../app/lazy-route';
import { managedSectionLoaders } from '../../app/route-preload';
import { useI18n } from '../../shared/i18n';
import { Empty, EmptyHeader, EmptyMedia, EmptyTitle } from '../../shared/ui/empty';
import { ResourcePageHeader } from '../../shared/ui/resource-page-header';
import { useWorkspace } from '../../shared/workspaces/context';
import { isAgentCreateLocation } from './agents/creation-route';
import { type ManagedAgentSection } from './types';
import { currentPathname, managedWorkspaceIdFromPath } from './utils';

const LazyEnvironmentsPage = lazyRoute(managedSectionLoaders.environments, (m) => m.EnvironmentsPage);
const LazyAgentQuickstartPage = lazyRoute(managedSectionLoaders.quickstart, (m) => m.AgentQuickstartPage);
const LazyObservabilityPage = lazyRoute(
  () => import('../observability/ObservabilityPage'),
  (m) => m.ObservabilityPage,
);
const LazyAgentCreatePage = lazyRoute(
  () => import('./agents/AgentCreatePage'),
  (m) => m.AgentCreatePage,
);
const LazyManagedResourceSection = lazyRoute(
  managedSectionLoaders.managedResources,
  (m) => m.ManagedResourceSectionPage,
);

function DreamingSectionPage() {
  const { msg } = useI18n();
  return (
    <section className="min-h-[calc(100vh-48px)] text-foreground">
      <ResourcePageHeader title={msg('managedAgents.dreams.title', 'Dreaming')} contentGap="content" />
      <Empty className="min-h-[260px] py-12">
        <EmptyHeader>
          <EmptyMedia variant="icon">
            <Brain className="size-5" aria-hidden />
          </EmptyMedia>
          <EmptyTitle>{msg('managedAgents.dreams.unavailable', 'Dreaming is not connected.')}</EmptyTitle>
        </EmptyHeader>
      </Empty>
    </section>
  );
}

export function ManagedAgentsPage({ section }: { section: ManagedAgentSection }) {
  const { activeWorkspaceId, selectWorkspace } = useWorkspace();
  const routeWorkspaceId = managedWorkspaceIdFromPath(currentPathname());
  useEffect(() => {
    if (routeWorkspaceId && routeWorkspaceId !== activeWorkspaceId) {
      selectWorkspace(routeWorkspaceId);
    }
  }, [activeWorkspaceId, routeWorkspaceId, selectWorkspace]);

  if (section === 'agents' && isAgentCreateLocation()) {
    return <LazyAgentCreatePage workspaceId={routeWorkspaceId || activeWorkspaceId} />;
  }

  if (section === 'quickstart') {
    return <LazyAgentQuickstartPage />;
  }

  if (section === 'observability') {
    return <LazyObservabilityPage key={activeWorkspaceId} scope={{ kind: 'workspace' }} />;
  }

  if (section === 'environments') {
    return <LazyEnvironmentsPage />;
  }

  if (section === 'dreams') {
    return <DreamingSectionPage />;
  }

  return <LazyManagedResourceSection section={section} routeWorkspaceId={routeWorkspaceId} />;
}

export type { ManagedAgentSection } from './types';
