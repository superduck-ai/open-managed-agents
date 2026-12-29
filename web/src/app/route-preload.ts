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

type LoaderKey = keyof typeof routeModuleLoaders;

const prefetchedKeys = new Set<string>();

function triggerPreload(key: LoaderKey, extra?: () => Promise<unknown>) {
  if (!prefetchedKeys.has(key)) {
    prefetchedKeys.add(key);
    void routeModuleLoaders[key]().catch(() => {
      prefetchedKeys.delete(key);
    });
  }
  if (extra) {
    void extra().catch(() => undefined);
  }
}

function normalizedPathname(href: string): string {
  const withoutOrigin = href.replace(/^https?:\/\/[^/]+/, '');
  const withoutQuery = withoutOrigin.split(/[?#]/, 1)[0] ?? '';
  return withoutQuery.replace(/\/+$/, '') || '/';
}

const sectionPreloadRules: Array<{ pattern: RegExp; key: LoaderKey; extra?: () => Promise<unknown> }> = [
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/(?:dashboard)?$/,
    key: 'dashboard',
    extra: () => import('../features/dashboard/home'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/files(?:\/|$)/,
    key: 'dashboard',
    extra: () => import('../features/dashboard/files'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/skills(?:\/|$)/,
    key: 'dashboard',
    extra: () => import('../features/skills/WorkspaceSkillsPage'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/batches(?:\/|$)/,
    key: 'dashboard',
    extra: () => import('../features/dashboard/batches'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/(?:agent-quickstart|quickstart)(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/quickstart/AgentQuickstartPage'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/agents(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/agents/AgentsResourcePage'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/sessions\/[^/]+$/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/sessions/SessionDetailPage'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/sessions$/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/resources/entities'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/deployments(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/resources/entities'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/environments(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/environments/EnvironmentsPage'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/(?:vaults|credential-vaults|memory-stores)(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/managed-agents/resources/entities'),
  },
  {
    pattern: /^(?:\/workspaces\/[^/]+)?\/observability(?:\/|$)/,
    key: 'managedAgents',
    extra: () => import('../features/observability/ObservabilityPage'),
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
      triggerPreload(rule.key, rule.extra);
      return;
    }
  }
}

export function resetRoutePreloadCacheForTest() {
  prefetchedKeys.clear();
}
