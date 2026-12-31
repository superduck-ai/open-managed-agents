import { useWorkspace } from '../../shared/workspaces/context';
import { useEffect } from 'react';
import { lazyExport } from '../../shared/lib/lazy';
import { EnvironmentsPage } from './environments/EnvironmentsPage';
import { AgentQuickstartPage } from './quickstart/AgentQuickstartPage';
import { DreamingPage, ManagedResourcePage, resourceConfigs } from './resources/ManagedResources';
import { type ManagedAgentSection } from './types';
import { currentPathname, managedWorkspaceIdFromPath } from './utils';
import { isAgentCreateLocation } from './agents/creation-route';

const AgentCreatePage = lazyExport(() => import('./agents/AgentCreatePage'), 'AgentCreatePage');
const ObservabilityPage = lazyExport(() => import('../observability/ObservabilityPage'), 'ObservabilityPage');

export function ManagedAgentsPage({ section }: { section: ManagedAgentSection }) {
  const { activeWorkspaceId, selectWorkspace } = useWorkspace();
  const routeWorkspaceId = managedWorkspaceIdFromPath(currentPathname());
  useEffect(() => {
    if (routeWorkspaceId && routeWorkspaceId !== activeWorkspaceId) {
      selectWorkspace(routeWorkspaceId);
    }
  }, [activeWorkspaceId, routeWorkspaceId, selectWorkspace]);

  if (section === 'agents' && isAgentCreateLocation()) {
    return <AgentCreatePage workspaceId={routeWorkspaceId || activeWorkspaceId} />;
  }

  if (section === 'quickstart') {
    return <AgentQuickstartPage />;
  }

  if (section === 'observability') {
    return <ObservabilityPage key={activeWorkspaceId} scope={{ kind: 'workspace' }} />;
  }

  if (section === 'environments') {
    return <EnvironmentsPage />;
  }

  if (section === 'dreams') {
    return <DreamingPage />;
  }

  return <ManagedResourcePage config={resourceConfigs[section]} routeWorkspaceId={routeWorkspaceId} />;
}

export type { ManagedAgentSection } from './types';
