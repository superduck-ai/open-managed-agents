import { preloadAnthropicSdk } from '../../shared/api/anthropic';

export type RoutePrefetcher = () => Promise<unknown>;

const loadOrganizationSettings: RoutePrefetcher = () => import('../../features/settings/OrganizationSettingsPage');
const loadAnalytics: RoutePrefetcher = () => import('../../features/analytics/AnalyticsPages');

const defaultPrefetchers: Record<string, RoutePrefetcher> = {
  '/agent-quickstart': () => preloadAnthropicSdk(),
  '/skills': () => import('../../features/skills/WorkspaceSkillsPage'),
  '/channels': () => import('../../features/managed-agents/channels/ChannelsPage'),
  '/identities': () => import('../../features/managed-agents/identities/IdentitiesPage'),
  '/mcp-servers': () => import('../../features/mcp-servers/MCPServersPage'),
  '/mcp-tunnels': () => import('../../features/mcp-tunnels/McpTunnelsPage'),
  '/webhooks': () => import('../../features/settings/WorkspaceWebhooksPage'),
  '/observability': () => import('../../features/observability/ObservabilityPage'),
  '/settings/llm': () => import('../../features/llm-providers/LLMModelsPage'),
  '/keys': () => import('../../features/settings/WorkspaceApiKeysPage'),
  '/settings/telemetry': loadOrganizationSettings,
  '/settings/members': loadOrganizationSettings,
  '/settings/workspaces': loadOrganizationSettings,
  '/settings/organization': loadOrganizationSettings,
  '/settings/profile': loadOrganizationSettings,
  '/settings/appearance': loadOrganizationSettings,
  '/usage': loadAnalytics,
  '/cost': loadAnalytics,
};

const prefetched = new Set<string>();
const inFlight = new Map<string, Promise<void>>();
let customPrefetchers: Record<string, RoutePrefetcher> | null = null;

function routePrefetchKey(href: string) {
  const pathname = href.split(/[?#]/, 1)[0].replace(/\/+$/, '') || '/';
  return pathname.replace(/^\/(?:settings\/)?workspaces\/[^/]+/, '') || '/';
}

export function hasConsoleRoutePrefetcher(href: string) {
  return Boolean((customPrefetchers ?? defaultPrefetchers)[routePrefetchKey(href)]);
}

export function prefetchConsoleRoute(href: string): Promise<void> {
  const key = routePrefetchKey(href);
  if (prefetched.has(key)) return Promise.resolve();
  const existing = inFlight.get(key);
  if (existing) return existing;
  const loader = (customPrefetchers ?? defaultPrefetchers)[key];
  if (!loader) return Promise.resolve();
  const task = Promise.resolve()
    .then(loader)
    .then(
      () => {
        prefetched.add(key);
      },
      () => undefined,
    )
    .finally(() => {
      inFlight.delete(key);
    });
  inFlight.set(key, task);
  return task;
}

export function setConsoleRoutePrefetchersForTest(prefetchers: Record<string, RoutePrefetcher> | null) {
  customPrefetchers = prefetchers;
  prefetched.clear();
  inFlight.clear();
}
