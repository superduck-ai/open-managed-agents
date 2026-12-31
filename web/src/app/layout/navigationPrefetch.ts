import { preloadAnthropicSdk } from '../../shared/api/anthropic';

export type RoutePrefetcher = () => Promise<unknown>;

const loadOrgSettings: RoutePrefetcher = () => import('../../features/settings/OrganizationSettingsPage');
const loadAnalytics: RoutePrefetcher = () => import('../../features/analytics/AnalyticsPages');

const defaultPrefetchers: Record<string, RoutePrefetcher> = {
  '/agent-quickstart': preloadAnthropicSdk,
  '/skills': () => import('../../features/skills/WorkspaceSkillsPage'),
  '/channels': () => import('../../features/managed-agents/channels/ChannelsPage'),
  '/identities': () => import('../../features/managed-agents/identities/IdentitiesPage'),
  '/mcp-servers': () => import('../../features/mcp-servers/MCPServersPage'),
  '/mcp-tunnels': () => import('../../features/mcp-tunnels/McpTunnelsPage'),
  '/webhooks': () => import('../../features/settings/WorkspaceWebhooksPage'),
  '/observability': () => import('../../features/observability/ObservabilityPage'),
  '/settings/llm': () => import('../../features/llm-providers/LLMModelsPage'),
  '/keys': () => import('../../features/settings/WorkspaceApiKeysPage'),
  '/settings/telemetry': loadOrgSettings,
  '/settings/members': loadOrgSettings,
  '/settings/workspaces': loadOrgSettings,
  '/settings/organization': loadOrgSettings,
  '/settings/profile': loadOrgSettings,
  '/settings/appearance': loadOrgSettings,
  '/usage': loadAnalytics,
  '/cost': loadAnalytics,
};

const prefetched = new Set<string>();
const inFlight = new Map<string, Promise<void>>();
let customPrefetchers: Record<string, RoutePrefetcher> | null = null;

const routePrefetchKey = (href: string) =>
  (href.split(/[?#]/, 1)[0].replace(/\/+$/, '') || '/').replace(/^\/(?:settings\/)?workspaces\/[^/]+/, '') || '/';

export const hasConsoleRoutePrefetcher = (href: string) =>
  Boolean((customPrefetchers ?? defaultPrefetchers)[routePrefetchKey(href)]);

export const consoleRoutePrefetchProps = (href: string) => ({
  onPointerEnter: () => void prefetchConsoleRoute(href),
  onFocus: () => void prefetchConsoleRoute(href),
});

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
      () => void prefetched.add(key),
      () => undefined,
    )
    .finally(() => void inFlight.delete(key));
  inFlight.set(key, task);
  return task;
}

export function setConsoleRoutePrefetchersForTest(prefetchers: Record<string, RoutePrefetcher> | null) {
  customPrefetchers = prefetchers;
  prefetched.clear();
  inFlight.clear();
}
