import { productIcons } from '@/shared/icons/product-icons';
import { useI18n } from '../../../shared/i18n';
import { Empty, EmptyHeader, EmptyMedia, EmptyTitle } from '../../../shared/ui/empty';
import { ResourcePageHeader } from '../../../shared/ui/resource-page-header';
import { useWorkspace } from '../../../shared/workspaces/context';
import { Bot, Brain } from 'lucide-react';
import { type ReactNode, useEffect, useState } from 'react';
import { lazyRoute } from '../../../app/lazy-route';
import { managedSectionLoaders } from '../../../app/route-preload';
import { CompactChip, StatusPill } from '../components/common';
import { type ManagedAgentSection, type ManagedEntitySection, type ResourceConfig } from '../types';
import { currentPathname, managedAgentIdFromPath, managedEntityIdFromPath } from '../utils';

const LazyAgentsResourcePage = lazyRoute(managedSectionLoaders.agentsList, (m) => m.AgentsResourcePage);
const LazyAgentDetailPage = lazyRoute(
  () => import('../agents/detail'),
  (m) => m.AgentDetailPage,
);
const LazySessionDetailPage = lazyRoute(
  () => import('../sessions/SessionDetailPage'),
  (m) => m.SessionDetailPage,
);
const LazyManagedEntityDetailPage = lazyRoute(
  () => import('./detail'),
  (m) => m.ManagedEntityDetailPage,
);
const LazyManagedEntitiesPage = lazyRoute(managedSectionLoaders.entities, (m) => m.ManagedEntitiesPage);

export const deploymentRows: Array<Record<string, ReactNode>> = [
  {
    ID: 'dep_7be...RBZ1oL',
    Name: 'deployment-sandbox-1781760043...',
    Status: <StatusPill>Archived</StatusPill>,
    Agent: <CompactChip icon={Bot}>agent_FKb8Gkiy3...</CompactChip>,
    Trigger: 'Manual',
    Created: '2 hours ago',
  },
  {
    ID: 'dep_zcT...rRpT1v',
    Name: 'go-sdk-manual-run-deployment-1...',
    Status: <StatusPill>Archived</StatusPill>,
    Agent: <CompactChip icon={Bot}>agent_PIXRdYnbh...</CompactChip>,
    Trigger: 'Manual',
    Created: '2 hours ago',
  },
  {
    ID: 'dep_yeM...swefHi',
    Name: 'Updated order triage',
    Status: <StatusPill>Archived</StatusPill>,
    Agent: <CompactChip icon={Bot}>agent_3Ss9giOjp...</CompactChip>,
    Trigger: 'Manual',
    Created: '2 hours ago',
  },
  {
    ID: 'dep_9Bw...19F73P',
    Name: 'deployment-sandbox-1781759888...',
    Status: <StatusPill>Archived</StatusPill>,
    Agent: <CompactChip icon={Bot}>agent_UiozOnkBS...</CompactChip>,
    Trigger: 'Manual',
    Created: '2 hours ago',
  },
  {
    ID: 'dep_u2f...wxMWqs',
    Name: 'go-sdk-manual-run-deployment-1...',
    Status: <StatusPill>Archived</StatusPill>,
    Agent: <CompactChip icon={Bot}>agent_TqIatVd2cE...</CompactChip>,
    Trigger: 'Manual',
    Created: '2 hours ago',
  },
];

export const agentRows: Array<Record<string, ReactNode>> = [
  {
    ID: 'agent_pyFfN...yKtN6c',
    Name: 'Structured extractor',
    Model: '—',
    Status: <StatusPill>Active</StatusPill>,
    Created: '7 minutes ago',
    'Last updated': '7 minutes ago',
  },
  {
    ID: 'agent_p5M3v...1Mcu0R',
    Name: 'agent_d7f1f3b8e6a6_1',
    Model: '—',
    Status: <StatusPill>Active</StatusPill>,
    Created: '15 minutes ago',
    'Last updated': '15 minutes ago',
  },
  {
    ID: 'agent_jR13P...BHjtj8',
    Name: 'agent_5e2f4a9c0b12_2',
    Model: '—',
    Status: <StatusPill>Active</StatusPill>,
    Created: '34 minutes ago',
    'Last updated': '33 minutes ago',
  },
];

export const resourceConfigs: Record<
  Exclude<ManagedAgentSection, 'quickstart' | 'dreams' | 'observability'>,
  ResourceConfig
> = {
  agents: {
    section: 'agents',
    title: 'Agents',
    description: 'Create and manage autonomous agents.',
    createLabel: 'Create agent',
    searchPlaceholder: 'Search by name or exact ID',
    filters: ['Created  All time', 'Status  Active'],
    columns: ['ID', 'Name', 'Model', 'Status', 'Created', 'Last updated'],
    emptyTitle: 'No agents yet',
    emptyBody: 'Create an agent to start building managed workflows.',
    emptyIcon: productIcons.agents,
    rows: agentRows,
  },
  sessions: {
    section: 'sessions',
    title: 'Sessions',
    description: 'Trace and debug Open Managed Agents sessions.',
    createLabel: 'Create session',
    searchPrefix: 'ID',
    searchPlaceholder: 'Search by session ID',
    filters: ['Created  All time', 'Agent  All', 'Deployment  All', 'Status  Active'],
    columns: ['ID', 'Name', 'Status', 'Agent', 'Cost', 'Tokens in / out', 'Created', 'Updated'],
    emptyTitle: 'No sessions yet',
    emptyBody: 'Create a session to trace and debug it here.',
    emptyIcon: productIcons.sessions,
  },
  deployments: {
    section: 'deployments',
    title: 'Deployments',
    description: 'A deployment binds an agent to credentials, an environment, and a schedule so it can run on its own.',
    createLabel: 'Create deployment',
    searchPlaceholder: 'Search by name or exact ID',
    filters: ['Agent  All', 'Status  All'],
    columns: ['ID', 'Name', 'Status', 'Agent', 'Trigger', 'Created'],
    emptyTitle: 'No deployments yet',
    emptyBody: 'Create a deployment to bind an agent to credentials, an environment, and a schedule.',
    emptyIcon: productIcons.deployments,
    rows: deploymentRows,
  },
  environments: {
    section: 'environments',
    title: 'Environments',
    description: 'Configuration template for containers, such as sessions or code execution.',
    createLabel: 'Create environment',
    searchPlaceholder: 'Search by name or exact ID',
    filters: ['Status  All'],
    columns: ['ID', 'Name', 'Status', 'Type', 'Updated at'],
    emptyTitle: 'No environments yet',
    emptyBody: 'Create your first environment to get started.',
    emptyIcon: productIcons.environments,
  },
  'credential-vaults': {
    section: 'credential-vaults',
    title: 'Credential vaults',
    description: 'Manage credential vaults that provide your agents with access to MCP servers and other tools.',
    createLabel: 'Create vault',
    searchPlaceholder: 'Search by name or exact ID',
    filters: ['Status  All'],
    columns: ['ID', 'Name', 'Status', 'Created'],
    emptyTitle: 'No vaults yet',
    emptyBody: 'Create your first vault to get started.',
    emptyIcon: productIcons.vaults,
  },
  'memory-stores': {
    section: 'memory-stores',
    title: 'Memory stores',
    description: 'Browse and manage persistent memory for your agents.',
    createLabel: 'Create memory store',
    searchPlaceholder: 'Search by name or exact ID',
    filters: ['Created  All time', 'Status  Active'],
    columns: ['', 'ID', 'Name', 'Status', 'Created'],
    emptyTitle: 'No memory stores yet',
    emptyBody: 'Create a memory store to give agents persistent, cross-session memory.',
    emptyIcon: productIcons.memory,
  },
};

function useWindowPathname(enabled: boolean) {
  const [pathname, setPathname] = useState(currentPathname);
  useEffect(() => {
    if (!enabled) {
      return undefined;
    }
    const syncPathname = () => setPathname(currentPathname());
    window.addEventListener('popstate', syncPathname);
    return () => window.removeEventListener('popstate', syncPathname);
  }, [enabled]);
  return pathname;
}

export function ManagedResourcePage({
  config,
  routeWorkspaceId,
}: {
  config: ResourceConfig;
  routeWorkspaceId?: string;
}) {
  const { activeWorkspaceId } = useWorkspace();
  const trackedPathname = useWindowPathname(config.section === 'sessions');
  const pathname = config.section === 'sessions' ? trackedPathname : currentPathname();
  if (config.section !== 'agents') {
    const entityConfig = config as ResourceConfig & { section: ManagedEntitySection };
    const detailId = managedEntityIdFromPath(entityConfig.section, pathname);
    if (detailId) {
      if (entityConfig.section === 'sessions') {
        return (
          <LazySessionDetailPage
            key={`${routeWorkspaceId ?? activeWorkspaceId}:${detailId}`}
            config={entityConfig}
            sessionId={detailId}
          />
        );
      }
      return <LazyManagedEntityDetailPage config={entityConfig} entityId={detailId} />;
    }
    return <LazyManagedEntitiesPage config={entityConfig} />;
  }

  const agentId = managedAgentIdFromPath(pathname);
  if (agentId) {
    return <LazyAgentDetailPage agentId={agentId} routeWorkspaceId={routeWorkspaceId} />;
  }

  return <LazyAgentsResourcePage config={config} routeWorkspaceId={routeWorkspaceId} />;
}

export function ManagedResourceSectionPage({
  section,
  routeWorkspaceId,
}: {
  section: Exclude<ManagedAgentSection, 'quickstart' | 'dreams' | 'observability'>;
  routeWorkspaceId?: string;
}) {
  return <ManagedResourcePage config={resourceConfigs[section]} routeWorkspaceId={routeWorkspaceId} />;
}

export function DreamingPage() {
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
