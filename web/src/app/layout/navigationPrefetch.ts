import { preloadAnthropicSdk } from '../../shared/api/anthropic';

export type RoutePrefetcher = () => Promise<unknown>;

const defaultPrefetchers: Record<string, RoutePrefetcher> = {
  '/quickstart': () => preloadAnthropicSdk(),
  '/agent-quickstart': () => preloadAnthropicSdk(),
  '/skills': () => import('../../features/skills/WorkspaceSkillsPage'),
  '/channels': () => import('../../features/managed-agents/channels/ChannelsPage'),
  '/identities': () => import('../../features/managed-agents/identities/IdentitiesPage'),
  '/mcp-servers': () => import('../../features/mcp-servers/MCPServersPage'),
  '/mcp-tunnels': () => import('../../features/mcp-tunnels/McpTunnelsPage'),
  '/webhooks': () => import('../../features/settings/WorkspaceWebhooksPage'),
  '/batches': () => import('../../features/dashboard/batches'),
  '/observability': () => import('../../features/observability/ObservabilityPage'),
  '/llm-models': () => import('../../features/llm-providers/LLMModelsPage'),
  '/api-keys': () => import('../../features/settings/WorkspaceApiKeysPage'),
  '/keys': () => import('../../features/settings/WorkspaceApiKeysPage'),
  '/organization': () => import('../../features/settings/OrganizationSettingsPage'),
  '/members': () => import('../../features/settings/OrganizationSettingsPage'),
  '/usage': () => import('../../features/analytics/AnalyticsPages'),
  '/cost': () => import('../../features/analytics/AnalyticsPages'),
  '/logs': () => import('../../features/analytics/AnalyticsPages'),
  '/caching': () => import('../../features/analytics/AnalyticsPages'),
  '/rate-limits': () => import('../../features/analytics/AnalyticsPages'),
  '/workbench': () => import('../../features/workbench/WorkbenchPage'),
};

const prefetched = new Set<string>();
const inFlight = new Map<string, Promise<void>>();
let customPrefetchers: Record<string, RoutePrefetcher> | null = null;

function routePrefetchKey(href: string) {
  const pathname = href.split(/[?#]/, 1)[0].replace(/\/+$/, '') || '/';
  return pathname.replace(/^\/(?:settings\/)?workspaces\/[^/]+/, '') || '/';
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
