import { loadCachedModule } from './lazy-route';

export const routeModuleLoaders = {
  login: () => import('../features/auth/LoginPage'),
  invitations: () => import('../features/organizations/InvitationsPage'),
  platformAdminLayout: () => import('../features/platform-admin/PlatformAdminLayout'),
  platformOrganizations: () => import('../features/platform-admin/OrganizationsPage'),
  platformOrganizationDetail: () => import('../features/platform-admin/OrganizationDetailPage'),
  platformAdministrators: () => import('../features/platform-admin/SuperAdministratorsPage'),
  platformSkills: () => import('../features/platform-admin/skills/SystemSkillsPage'),
  platformOAuth: () => import('../features/platform-admin/oauth/OAuthProvidersPage'),
  dashboard: () => import('../features/dashboard/DashboardSectionRouter'),
  fileDetails: () => import('../features/dashboard/FileDetailsPage'),
  workbench: () => import('../features/workbench/WorkbenchPage'),
  analytics: () => import('../features/analytics/AnalyticsPages'),
  evaluations: () => import('../features/evaluations/EvaluationsPage'),
  evaluationDataset: () => import('../features/evaluations/DatasetDetailPage'),
  evaluationTask: () => import('../features/evaluations/TaskDetailPage'),
  managedAgents: () => import('../features/managed-agents/ManagedAgentsPage'),
  channels: () => import('../features/managed-agents/channels/ChannelsPage'),
  channelWizard: () => import('../features/managed-agents/channels/ChannelWizardPage'),
  channelDetail: () => import('../features/managed-agents/channels/ChannelDetailPage'),
  identities: () => import('../features/managed-agents/identities/IdentitiesPage'),
  mcpServers: () => import('../features/mcp-servers/MCPServersPage'),
  mcpTunnels: () => import('../features/mcp-tunnels/McpTunnelsPage'),
  mcpTunnelDetail: () => import('../features/mcp-tunnels/McpTunnelDetailPage'),
  llmModels: () => import('../features/llm-providers/LLMModelsPage'),
  organizationSettings: () => import('../features/settings/OrganizationSettingsPage'),
  workspaceApiKeys: () => import('../features/settings/WorkspaceApiKeysPage'),
  workspaceWebhooks: () => import('../features/settings/WorkspaceWebhooksPage'),
} as const;

export const dashboardSectionLoaders = {
  home: () => import('../features/dashboard/home'),
  batches: () => import('../features/dashboard/batches'),
  files: () => import('../features/dashboard/files'),
  skills: () => import('../features/skills/WorkspaceSkillsPage'),
} as const;

export const managedSectionLoaders = {
  environments: () => import('../features/managed-agents/environments/EnvironmentsPage'),
  quickstart: () => import('../features/managed-agents/quickstart/AgentQuickstartPage'),
  managedResources: () => import('../features/managed-agents/resources/ManagedResources'),
  agentsList: () => import('../features/managed-agents/agents/AgentsResourcePage'),
  entities: () => import('../features/managed-agents/resources/entities'),
} as const;

type LoaderKey = keyof typeof routeModuleLoaders;
type ManagedSectionKey = keyof typeof managedSectionLoaders;
type DashboardSectionKey = keyof typeof dashboardSectionLoaders;

const prefetchedKeys = new Set<string>();

function preloadByKey(cacheKey: string, loader: () => Promise<unknown>) {
  if (prefetchedKeys.has(cacheKey)) {
    return;
  }
  prefetchedKeys.add(cacheKey);
  void loadCachedModule(loader).catch(() => {
    prefetchedKeys.delete(cacheKey);
  });
}

function triggerPreload(
  key: LoaderKey,
  managedSections: readonly ManagedSectionKey[] = [],
  dashboardSections: readonly DashboardSectionKey[] = [],
) {
  preloadByKey(`route:${key}`, routeModuleLoaders[key]);
  for (const section of managedSections) {
    preloadByKey(`managed:${section}`, managedSectionLoaders[section]);
  }
  for (const section of dashboardSections) {
    preloadByKey(`dashboard:${section}`, dashboardSectionLoaders[section]);
  }
}

function normalizedPathname(href: string): string {
  const withoutOrigin = href.replace(/^https?:\/\/[^/]+/, '');
  const withoutQuery = withoutOrigin.split(/[?#]/, 1)[0] ?? '';
  return withoutQuery.replace(/\/+$/, '') || '/';
}

const sectionPreloadRules: Array<{
  pattern: RegExp;
  key: LoaderKey;
  managed?: readonly ManagedSectionKey[];
  dashboard?: readonly DashboardSectionKey[];
}> = [
  { pattern: /^(?:\/workspaces\/[^/]+)?\/(?:dashboard)?$/, key: 'dashboard', dashboard: ['home'] },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/files(?:\/|$)/, key: 'dashboard', dashboard: ['files'] },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/skills(?:\/|$)/, key: 'dashboard', dashboard: ['skills'] },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/batches(?:\/|$)/, key: 'dashboard', dashboard: ['batches'] },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/(?:agent-quickstart|quickstart)(?:\/|$)/,
    key: 'managedAgents',
    managed: ['quickstart'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/agents(?:\/|$)/,
    key: 'managedAgents',
    managed: ['managedResources', 'agentsList'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/sessions(?:\/|$)/,
    key: 'managedAgents',
    managed: ['managedResources', 'entities'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/deployments(?:\/|$)/,
    key: 'managedAgents',
    managed: ['managedResources', 'entities'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/environments(?:\/|$)/,
    key: 'managedAgents',
    managed: ['environments'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/(?:vaults|credential-vaults|memory-stores)(?:\/|$)/,
    key: 'managedAgents',
    managed: ['managedResources', 'entities'],
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/observability(?:\/|$)/,
    key: 'managedAgents',
  },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/evaluations(?:\/|$)/, key: 'evaluations' },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/channels(?:\/|$)/, key: 'channels' },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/identities(?:\/|$)/, key: 'identities' },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/mcp-servers(?:\/|$)/, key: 'mcpServers' },
  { pattern: /^\/settings\/workspaces\/[^/]+\/mcp-tunnels(?:\/|$)/, key: 'mcpTunnels' },
  { pattern: /^\/settings\/workspaces\/[^/]+\/keys(?:\/|$)/, key: 'workspaceApiKeys' },
  { pattern: /^\/settings\/workspaces\/[^/]+\/webhooks(?:\/|$)/, key: 'workspaceWebhooks' },
  { pattern: /^\/settings\/llm(?:\/|$)/, key: 'llmModels' },
  { pattern: /^\/settings(?:\/|$)/, key: 'organizationSettings' },
  { pattern: /^(?:\/workspaces\/[^/]+)?\/(?:usage|caching|rate-limits|cost|logs)(?:\/|$)/, key: 'analytics' },
  { pattern: /^\/workbench(?:\/|$)/, key: 'workbench' },
  { pattern: /^\/platform-admin(?:\/|$)/, key: 'platformAdminLayout' },
];

export function preloadRouteForHref(href: string) {
  if (!href || /^(?:https?:\/\/|mailto:|tel:|#)/i.test(href)) {
    return;
  }
  const path = normalizedPathname(href);
  for (const rule of sectionPreloadRules) {
    if (rule.pattern.test(path)) {
      triggerPreload(rule.key, rule.managed, rule.dashboard);
      return;
    }
  }
}

const CORE_SIDEBAR_PREFETCH_HREFS = ['/sessions', '/agents', '/deployments', '/environments', '/quickstart'] as const;

type NetworkInfo = { saveData?: boolean; effectiveType?: string };

export function shouldSkipIdlePrefetch(): boolean {
  if (typeof navigator === 'undefined') return true;
  const connection = (navigator as Navigator & { connection?: NetworkInfo }).connection;
  return Boolean(connection?.saveData || connection?.effectiveType === 'slow-2g' || connection?.effectiveType === '2g');
}

export function prefetchCoreSidebarRoutes() {
  if (shouldSkipIdlePrefetch()) {
    return;
  }
  for (const href of CORE_SIDEBAR_PREFETCH_HREFS) {
    preloadRouteForHref(href);
  }
}

export function scheduleIdleSidebarPrefetch(delayMs = 300): () => void {
  if (typeof window === 'undefined' || shouldSkipIdlePrefetch()) {
    return () => undefined;
  }
  let cancelled = false;
  const run = () => {
    if (!cancelled) {
      prefetchCoreSidebarRoutes();
    }
  };
  const win = window as Window & {
    requestIdleCallback?: (callback: () => void, options?: { timeout?: number }) => number;
    cancelIdleCallback?: (id: number) => void;
  };
  if (typeof win.requestIdleCallback === 'function') {
    const idleId = win.requestIdleCallback(run, { timeout: 1200 });
    return () => {
      cancelled = true;
      win.cancelIdleCallback?.(idleId);
    };
  }
  const timerId = window.setTimeout(run, delayMs);
  return () => {
    cancelled = true;
    window.clearTimeout(timerId);
  };
}

export function resetRoutePreloadCacheForTest() {
  prefetchedKeys.clear();
}
