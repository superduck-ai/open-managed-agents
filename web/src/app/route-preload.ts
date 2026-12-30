import type { RouteDataPrefetchContext } from './route-data-prefetch';
import { getResolvedModule, loadCachedModule } from './lazy-route';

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

function preloadLoader(loader: () => Promise<unknown>): Promise<void> | undefined {
  if (getResolvedModule(loader) !== undefined) {
    return undefined;
  }
  return loadCachedModule(loader)
    .then(() => undefined)
    .catch(() => undefined);
}

function triggerPreload(
  key: LoaderKey,
  managedSections: readonly ManagedSectionKey[] = [],
  dashboardSections: readonly DashboardSectionKey[] = [],
): Promise<void> | undefined {
  const pending: Promise<void>[] = [];
  const push = (promise: Promise<void> | undefined) => {
    if (promise) pending.push(promise);
  };
  push(preloadLoader(routeModuleLoaders[key]));
  for (const section of managedSections) {
    push(preloadLoader(managedSectionLoaders[section]));
  }
  for (const section of dashboardSections) {
    push(preloadLoader(dashboardSectionLoaders[section]));
  }
  return pending.length ? Promise.all(pending).then(() => undefined) : undefined;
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

export function preloadRouteForHref(href: string): Promise<void> | undefined {
  if (!href || /^(?:https?:\/\/|mailto:|tel:|#)/i.test(href)) {
    return undefined;
  }
  const path = normalizedPathname(href);
  for (const rule of sectionPreloadRules) {
    if (rule.pattern.test(path)) {
      return triggerPreload(rule.key, rule.managed, rule.dashboard);
    }
  }
  return undefined;
}

const CORE_SIDEBAR_PREFETCH_HREFS = ['/quickstart', '/sessions', '/agents', '/deployments', '/environments'] as const;
const DATA_PREFETCH_PATH_PATTERN =
  /^(?:\/workspaces\/[^/]+)?\/(?:dashboard|sessions|agents|deployments|environments|agent-quickstart|quickstart)?$/;
const DEFAULT_IDLE_SETTLE_DELAY_MS = 1000;
const DEFAULT_IDLE_STAGGER_DELAY_MS = 300;
const DEFAULT_IDLE_TIMEOUT_MS = 1500;

const loadRouteDataPrefetch = () => import('./route-data-prefetch');

type NetworkInfo = { saveData?: boolean; effectiveType?: string };

export type IdleSidebarPrefetchOptions = {
  settleDelayMs?: number;
  staggerDelayMs?: number;
  idleTimeoutMs?: number;
  waitForLoad?: boolean;
};

export function shouldSkipIdlePrefetch(): boolean {
  if (typeof navigator === 'undefined') return true;
  const connection = (navigator as Navigator & { connection?: NetworkInfo }).connection;
  return Boolean(connection?.saveData || connection?.effectiveType === 'slow-2g' || connection?.effectiveType === '2g');
}

export function prefetchRouteDataForHref(href: string, context?: RouteDataPrefetchContext) {
  if (!context || !href || /^(?:https?:\/\/|mailto:|tel:|#)/i.test(href) || shouldSkipIdlePrefetch()) {
    return;
  }
  const path = normalizedPathname(href);
  if (!DATA_PREFETCH_PATH_PATTERN.test(path)) {
    return;
  }
  void loadCachedModule(loadRouteDataPrefetch)
    .then((module) => module.prefetchRouteData(path, context))
    .catch(() => undefined);
}

export function prefetchCoreSidebarRoutes() {
  if (shouldSkipIdlePrefetch()) {
    return;
  }
  for (const href of CORE_SIDEBAR_PREFETCH_HREFS) {
    preloadRouteForHref(href);
  }
}

export function scheduleIdleSidebarPrefetch(options?: number | IdleSidebarPrefetchOptions): () => void {
  if (typeof window === 'undefined' || shouldSkipIdlePrefetch()) {
    return () => undefined;
  }
  const resolved: IdleSidebarPrefetchOptions =
    typeof options === 'number' ? { settleDelayMs: options } : (options ?? {});
  const settleDelayMs = resolved.settleDelayMs ?? DEFAULT_IDLE_SETTLE_DELAY_MS;
  const staggerDelayMs = resolved.staggerDelayMs ?? DEFAULT_IDLE_STAGGER_DELAY_MS;
  const idleTimeoutMs = resolved.idleTimeoutMs ?? DEFAULT_IDLE_TIMEOUT_MS;
  const waitForLoad = resolved.waitForLoad ?? true;

  let cancelled = false;
  let timerId: number | undefined;
  let idleId: number | undefined;
  let nextIndex = 0;

  const win = window as Window & {
    requestIdleCallback?: (callback: () => void, opts?: { timeout?: number }) => number;
    cancelIdleCallback?: (id: number) => void;
  };

  const scheduleNext = () => {
    if (cancelled || nextIndex >= CORE_SIDEBAR_PREFETCH_HREFS.length || shouldSkipIdlePrefetch()) {
      return;
    }
    const runNext = () => {
      idleId = undefined;
      if (cancelled || shouldSkipIdlePrefetch()) {
        return;
      }
      const href = CORE_SIDEBAR_PREFETCH_HREFS[nextIndex];
      nextIndex += 1;
      if (href) {
        preloadRouteForHref(href);
      }
      if (nextIndex < CORE_SIDEBAR_PREFETCH_HREFS.length) {
        timerId = window.setTimeout(() => {
          timerId = undefined;
          scheduleNext();
        }, staggerDelayMs);
      }
    };
    if (typeof win.requestIdleCallback === 'function') {
      idleId = win.requestIdleCallback(runNext, { timeout: idleTimeoutMs });
    } else {
      runNext();
    }
  };

  const startSettleTimer = () => {
    if (cancelled) return;
    timerId = window.setTimeout(() => {
      timerId = undefined;
      scheduleNext();
    }, settleDelayMs);
  };

  let loadListener: (() => void) | undefined;
  if (waitForLoad && typeof document !== 'undefined' && document.readyState !== 'complete') {
    loadListener = () => {
      loadListener = undefined;
      startSettleTimer();
    };
    window.addEventListener('load', loadListener, { once: true });
  } else {
    startSettleTimer();
  }

  return () => {
    cancelled = true;
    if (loadListener) {
      window.removeEventListener('load', loadListener);
      loadListener = undefined;
    }
    if (timerId !== undefined) {
      window.clearTimeout(timerId);
      timerId = undefined;
    }
    if (idleId !== undefined) {
      win.cancelIdleCallback?.(idleId);
      idleId = undefined;
    }
  };
}

export function resetRoutePreloadCacheForTest() {}
