import { type ReactElement } from 'react';
import { lazyExport } from '../shared/lib/lazy';
import { createRootRoute, createRoute, createRouter, Navigate, redirect } from '@tanstack/react-router';
import { organizationSection, type OrganizationSection } from '../features/platform-admin/organizationNavigation';
import { InvitationEntryGate } from '../features/organizations/InvitationEntryGate';
import { invitationReturnTo } from '../features/organizations/api';
import { ConsoleLayout } from './layout/ConsoleLayout';
import { ProtectedConsoleLayout } from './layout/ProtectedConsoleLayout';
import { DashboardPage } from '../features/dashboard/DashboardPage';
import { LoginPage } from '../features/auth/LoginPage';
import { ManagedAgentsPage } from '../features/managed-agents/ManagedAgentsPage';
import { channelSessionsReturnTo } from '../features/managed-agents/sessions/sessionReturn';
import { LegacyLLMSettingsRedirect, LegacySettingsRedirect } from './layout/LegacySettingsRedirect';
import { normalizeReturnTo } from '../shared/auth/redirects';

function lazyRoute<T>(load: () => Promise<T>, key: keyof T): () => ReactElement {
  return lazyExport(
    load as unknown as () => Promise<Record<string, () => ReactElement>>,
    key as string,
  ) as () => ReactElement;
}

function lazyPropsRoute<P extends object>(load: () => Promise<unknown>, key: string): (props: P) => ReactElement {
  return lazyExport(load as () => Promise<Record<string, (props: P) => ReactElement>>, key);
}

const loadAnalytics = () => import('../features/analytics/AnalyticsPages');
const loadMcpServers = () => import('../features/mcp-servers/MCPServersPage');
const WorkbenchRoutePage = lazyRoute(() => import('../features/workbench/WorkbenchPage'), 'WorkbenchPage');
const PlatformAdminLayoutRoute = lazyRoute(
  () => import('../features/platform-admin/PlatformAdminLayout'),
  'PlatformAdminLayout',
);
const OrganizationsRoutePage = lazyRoute(
  () => import('../features/platform-admin/OrganizationsPage'),
  'OrganizationsPage',
);
const SuperAdministratorsRoutePage = lazyRoute(
  () => import('../features/platform-admin/SuperAdministratorsPage'),
  'SuperAdministratorsPage',
);
const SystemSkillsRoutePage = lazyRoute(
  () => import('../features/platform-admin/skills/SystemSkillsPage'),
  'SystemSkillsPage',
);
const OAuthProvidersRoutePage = lazyRoute(
  () => import('../features/platform-admin/oauth/OAuthProvidersPage'),
  'OAuthProvidersPage',
);
const OrganizationDetailRoutePage = lazyRoute(
  () => import('../features/platform-admin/OrganizationDetailPage'),
  'OrganizationDetailPage',
);
const InvitationsPage = lazyRoute(() => import('../features/organizations/InvitationsPage'), 'InvitationsPage');
const FileDetailsPage = lazyRoute(() => import('../features/dashboard/FileDetailsPage'), 'FileDetailsPage');
const LLMModelsPage = lazyRoute(() => import('../features/llm-providers/LLMModelsPage'), 'LLMModelsPage');
const UsagePage = lazyRoute(loadAnalytics, 'UsagePage');
const CachingPage = lazyRoute(loadAnalytics, 'CachingPage');
const RateLimitsPage = lazyRoute(loadAnalytics, 'RateLimitsPage');
const CostPage = lazyRoute(loadAnalytics, 'CostPage');
const LogsPage = lazyRoute(loadAnalytics, 'LogsPage');
const EvaluationsPage = lazyRoute(() => import('../features/evaluations/EvaluationsPage'), 'EvaluationsPage');
const DatasetDetailPage = lazyRoute(() => import('../features/evaluations/DatasetDetailPage'), 'DatasetDetailPage');
const TaskDetailPage = lazyRoute(() => import('../features/evaluations/TaskDetailPage'), 'TaskDetailPage');
const ChannelsPage = lazyRoute(() => import('../features/managed-agents/channels/ChannelsPage'), 'ChannelsPage');
const ChannelWizardPage = lazyPropsRoute<{ mode: 'create' | 'edit' }>(
  () => import('../features/managed-agents/channels/ChannelWizardPage'),
  'ChannelWizardPage',
);
const ChannelDetailPage = lazyRoute(
  () => import('../features/managed-agents/channels/ChannelDetailPage'),
  'ChannelDetailPage',
);
const IdentitiesPage = lazyRoute(
  () => import('../features/managed-agents/identities/IdentitiesPage'),
  'IdentitiesPage',
);
const MCPServersPage = lazyRoute(loadMcpServers, 'MCPServersPage');
const CreateMCPServerPage = lazyRoute(loadMcpServers, 'CreateMCPServerPage');
const MCPServerDetailPage = lazyRoute(loadMcpServers, 'MCPServerDetailPage');
const McpTunnelsPage = lazyRoute(() => import('../features/mcp-tunnels/McpTunnelsPage'), 'McpTunnelsPage');
const McpTunnelDetailPage = lazyRoute(
  () => import('../features/mcp-tunnels/McpTunnelDetailPage'),
  'McpTunnelDetailPage',
);
const OrganizationSettingsPage = lazyPropsRoute<{ section?: 'organization' | 'members' | 'retired' }>(
  () => import('../features/settings/OrganizationSettingsPage'),
  'OrganizationSettingsPage',
);
const WorkspaceApiKeysPage = lazyRoute(
  () => import('../features/settings/WorkspaceApiKeysPage'),
  'WorkspaceApiKeysPage',
);
const WorkspaceWebhooksPage = lazyRoute(
  () => import('../features/settings/WorkspaceWebhooksPage'),
  'WorkspaceWebhooksPage',
);
const WorkspaceSettingsRedirect = lazyPropsRoute<{ resource: 'keys' | 'webhooks' | 'telemetry' | 'mcp-tunnels' }>(
  () => import('../features/settings/WorkspaceSettingsRedirect'),
  'WorkspaceSettingsRedirect',
);

const rootRoute = createRootRoute({
  component: InvitationEntryGate,
});

const invitationsRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: 'invites',
  validateSearch: (search: Record<string, unknown>) => ({
    returnTo: invitationReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
  }),
  component: InvitationsPage,
});

const platformAdminRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: 'platform-admin',
  component: PlatformAdminLayoutRoute,
});
const platformOrganizationsRoute = createRoute({
  getParentRoute: () => platformAdminRoute,
  path: '/',
  component: OrganizationsRoutePage,
});
const platformAdministratorsRoute = createRoute({
  getParentRoute: () => platformAdminRoute,
  path: 'administrators',
  component: SuperAdministratorsRoutePage,
});
const platformSkillsRoute = createRoute({
  getParentRoute: () => platformAdminRoute,
  path: 'skills',
  validateSearch: (search: Record<string, unknown>): { skill?: string } => ({
    skill: typeof search.skill === 'string' ? search.skill : undefined,
  }),
  component: SystemSkillsRoutePage,
});
const platformOAuthRoute = createRoute({
  getParentRoute: () => platformAdminRoute,
  path: 'oauth',
  component: OAuthProvidersRoutePage,
});
const platformOrganizationDetailRoute = createRoute({
  getParentRoute: () => platformAdminRoute,
  path: 'organizations/$organizationUuid',
  validateSearch: (search: Record<string, unknown>): { view?: OrganizationSection } => ({
    view: organizationSection(search.view),
  }),
  component: OrganizationDetailRoutePage,
});
const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: 'login',
  validateSearch: (search: Record<string, unknown>) => ({
    returnTo: normalizeReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined),
  }),
  component: LoginPage,
});

const protectedRoute = createRoute({
  getParentRoute: () => rootRoute,
  id: 'protected',
  component: ProtectedConsoleLayout,
});

const consoleRoute = createRoute({
  getParentRoute: () => protectedRoute,
  id: 'console',
  component: ConsoleLayout,
});

const dashboardRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: '/',
  component: DashboardPage,
});

const dashboardAliasRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'dashboard',
  component: DashboardPage,
});

const workbenchRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workbench',
  component: WorkbenchRoutePage,
});

const workbenchPromptRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workbench/$promptId',
  component: WorkbenchRoutePage,
});

const playgroundRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'playground',
  component: () => <DashboardPage section="playground" />,
});

const workspacePlaygroundRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/playground',
  component: () => <DashboardPage section="playground" />,
});

const filesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'files',
  component: () => <DashboardPage section="files" />,
});

const workspaceFilesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/files',
  component: () => <DashboardPage section="files" />,
});

const workspaceFileDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/files/$fileId',
  component: FileDetailsPage,
});
const llmModelsAliasRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'llm-models',
  component: LegacyLLMSettingsRedirect,
});

const skillsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'skills',
  component: () => <DashboardPage section="skills" />,
});

const skillNewRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'skills/new',
  component: () => <DashboardPage section="skill-new" />,
});

const skillDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'skills/$skillId',
  component: () => <DashboardPage section="skill-detail" />,
});

const workspaceSkillsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/skills',
  component: () => <DashboardPage section="skills" />,
});

const workspaceSkillNewRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/skills/new',
  component: () => <DashboardPage section="skill-new" />,
});

const workspaceSkillDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/skills/$skillId',
  component: () => <DashboardPage section="skill-detail" />,
});

const batchesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'batches',
  component: () => <DashboardPage section="batches" />,
});

const workspaceBatchesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/batches',
  component: () => <DashboardPage section="batches" />,
});

const mcpServersRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'mcp-servers',
  component: MCPServersPage,
});

const workspaceMCPServersRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/mcp-servers',
  component: MCPServersPage,
});

const workspaceMCPServerNewRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/mcp-servers/new',
  component: CreateMCPServerPage,
});

const workspaceMCPServerDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/mcp-servers/$mcpServerId',
  component: MCPServerDetailPage,
});

const apiKeysRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'api-keys',
  component: () => <DashboardPage section="api-keys" />,
});

const workspaceLLMModelsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/llm-models',
  component: LegacyLLMSettingsRedirect,
});

const quickstartRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'quickstart',
  component: () => <ManagedAgentsPage section="quickstart" />,
});

const workspaceAgentQuickstartRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/agent-quickstart',
  component: () => <ManagedAgentsPage section="quickstart" />,
});

const sessionsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'sessions',
  component: () => <ManagedAgentsPage section="sessions" />,
});

const workspaceSessionsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/sessions',
  component: () => <ManagedAgentsPage section="sessions" />,
});

const sessionDetailSearch = (search: Record<string, unknown>) => ({
  segment: search.segment === 'debug' || search.segment === 'trace' ? search.segment : undefined,
  event: typeof search.event === 'string' && search.event.trim() ? search.event.trim() : undefined,
  trace_id:
    typeof search.trace_id === 'string' && search.trace_id.trim() && search.trace_id.trim().length <= 128
      ? search.trace_id.trim()
      : undefined,
  returnTo: channelSessionsReturnTo(typeof search.returnTo === 'string' ? search.returnTo : undefined) ?? undefined,
});

const evaluationsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'evaluations',
  component: EvaluationsPage,
});

const workspaceEvaluationsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/evaluations',
  component: EvaluationsPage,
});

const workspaceEvaluationDatasetRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/evaluations/datasets/$datasetId',
  component: DatasetDetailPage,
});

const workspaceEvaluationTaskRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/evaluations/tasks/$taskId',
  component: TaskDetailPage,
});

const workspaceSessionDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/sessions/$sessionId',
  validateSearch: sessionDetailSearch,
  component: () => <ManagedAgentsPage section="sessions" />,
});

const observabilityRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'observability',
  component: () => <ManagedAgentsPage section="observability" />,
});

const workspaceObservabilityRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/observability',
  component: () => <ManagedAgentsPage section="observability" />,
});

const deploymentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'deployments',
  component: () => <ManagedAgentsPage section="deployments" />,
});

const workspaceDeploymentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/deployments',
  component: () => <ManagedAgentsPage section="deployments" />,
});

const workspaceDeploymentDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/deployments/$deploymentId',
  component: () => <ManagedAgentsPage section="deployments" />,
});

const environmentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'environments',
  component: () => <ManagedAgentsPage section="environments" />,
});

const workspaceEnvironmentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/environments',
  component: () => <ManagedAgentsPage section="environments" />,
});

const workspaceEnvironmentDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/environments/$environmentId',
  component: () => <ManagedAgentsPage section="environments" />,
});

const channelsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'channels',
  component: ChannelsPage,
});

const channelCreateRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'channels/new',
  validateSearch: (search: Record<string, unknown>) => ({
    agentId: typeof search.agentId === 'string' ? search.agentId : undefined,
  }),
  component: () => <ChannelWizardPage mode="create" />,
});

const channelDetailSearch = (search: Record<string, unknown>) => ({
  tab: search.tab === 'sessions' ? ('sessions' as const) : undefined,
});

const channelDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'channels/$agentId/$channelId',
  validateSearch: channelDetailSearch,
  component: ChannelDetailPage,
});

const channelEditRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'channels/$agentId/$channelId/edit',
  component: () => <ChannelWizardPage mode="edit" />,
});

const workspaceChannelsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/channels',
  component: ChannelsPage,
});

const workspaceChannelCreateRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/channels/new',
  validateSearch: (search: Record<string, unknown>) => ({
    agentId: typeof search.agentId === 'string' ? search.agentId : undefined,
  }),
  component: () => <ChannelWizardPage mode="create" />,
});

const workspaceChannelDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/channels/$channelId',
  validateSearch: channelDetailSearch,
  component: ChannelDetailPage,
});

const legacyWorkspaceChannelDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/channels/$agentId/$channelId',
  validateSearch: channelDetailSearch,
  beforeLoad: ({ params: { workspaceId, channelId }, search }) => {
    throw redirect({
      to: '/workspaces/$workspaceId/channels/$channelId',
      params: { workspaceId, channelId },
      search,
      replace: true,
    });
  },
});

const workspaceChannelEditRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/channels/$agentId/$channelId/edit',
  component: () => <ChannelWizardPage mode="edit" />,
});

const identitiesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'identities',
  component: IdentitiesPage,
});

const workspaceIdentitiesRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/identities',
  component: IdentitiesPage,
});

const credentialVaultsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'credential-vaults',
  component: () => <ManagedAgentsPage section="credential-vaults" />,
});

const workspaceCredentialVaultsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/vaults',
  component: () => <ManagedAgentsPage section="credential-vaults" />,
});

const workspaceCredentialVaultDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/vaults/$vaultId',
  component: () => <ManagedAgentsPage section="credential-vaults" />,
});

const memoryStoresRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'memory-stores',
  component: () => <ManagedAgentsPage section="memory-stores" />,
});

const workspaceMemoryStoresRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/memory-stores',
  component: () => <ManagedAgentsPage section="memory-stores" />,
});

const workspaceMemoryStoreDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/memory-stores/$memoryStoreId',
  component: () => <ManagedAgentsPage section="memory-stores" />,
});

const dreamsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'dreams',
  component: () => <ManagedAgentsPage section="dreams" />,
});

const workspaceDreamsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/dreams',
  component: () => <ManagedAgentsPage section="dreams" />,
});

const usageRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'usage',
  component: UsagePage,
});

const usageCacheRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'usage/cache',
  component: CachingPage,
});

const usageLimitsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'usage/limits',
  component: RateLimitsPage,
});

const cachingRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'caching',
  component: CachingPage,
});

const rateLimitsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'rate-limits',
  component: RateLimitsPage,
});

const costRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'cost',
  component: CostPage,
});

const workspaceCostRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/cost',
  component: CostPage,
});

const logsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'logs',
  component: LogsPage,
});

const workspaceLogsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/logs',
  component: LogsPage,
});

const claudeCodeUsageRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'claude-code/usage',
  component: () => <DashboardPage section="claude-code-usage" />,
});

const claudeCodeSettingsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'claude-code/settings',
  component: () => <DashboardPage section="claude-code-settings" />,
});

const limitsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'limits',
  component: () => <DashboardPage section="limits" />,
});

const membersRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'members',
  component: () => <LegacySettingsRedirect to="/settings/members" />,
});

const billingRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'billing',
  component: () => <DashboardPage section="billing" />,
});

const agentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'agents',
  component: () => <ManagedAgentsPage section="agents" />,
});

const agentCreateRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'agents/new',
  component: () => <ManagedAgentsPage section="agents" />,
});

const agentDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'agents/$agentId',
  component: () => <ManagedAgentsPage section="agents" />,
});

const workspaceAgentsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/agents',
  component: () => <ManagedAgentsPage section="agents" />,
});

const workspaceAgentCreateRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/agents/new',
  component: () => <ManagedAgentsPage section="agents" />,
});

const workspaceAgentDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'workspaces/$workspaceId/agents/$agentId',
  component: () => <ManagedAgentsPage section="agents" />,
});

const serviceAccountsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'service-accounts',
  component: () => <DashboardPage section="service-accounts" />,
});

const privacyControlsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'privacy-controls',
  component: () => <DashboardPage section="privacy-controls" />,
});

const securityRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'security',
  component: () => <DashboardPage section="security" />,
});

const webhooksRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'webhooks',
  component: () => <WorkspaceSettingsRedirect resource="webhooks" />,
});

const telemetryRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'telemetry',
  component: () => <LegacySettingsRedirect to="/settings/telemetry" />,
});

const settingsWorkspaceMcpTunnelsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/mcp-tunnels',
  component: McpTunnelsPage,
});

const settingsWorkspaceMcpTunnelDetailRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/mcp-tunnels/$tunnelId',
  component: McpTunnelDetailPage,
});

const tagsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'tags',
  component: () => <DashboardPage section="tags" />,
});

const settingsWorkspaceLLMRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/llm',
  component: LegacyLLMSettingsRedirect,
});

const settingsLLMRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/llm',
  component: LLMModelsPage,
});

const settingsOrganizationLLMRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/llm/organization',
  component: LegacyLLMSettingsRedirect,
});

const settingsWorkspaceKeysRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/keys',
  component: WorkspaceApiKeysPage,
});

const settingsWorkspaceWebhooksRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/webhooks',
  component: WorkspaceWebhooksPage,
});

const settingsCostRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/cost',
  component: OrganizationSettingsPage,
});

const settingsWorkspaceTelemetryRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/workspaces/$workspaceId/telemetry',
  component: () => <LegacySettingsRedirect to="/settings/telemetry" />,
});

const settingsOrganizationRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/organization',
  component: OrganizationSettingsPage,
});

const settingsBillingRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/billing',
  component: () => <Navigate to="/billing" replace />,
});

const settingsLimitsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/limits',
  component: () => <OrganizationSettingsPage section="retired" />,
});

const settingsMembersRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/members',
  component: () => <OrganizationSettingsPage section="members" />,
});

const settingsServiceAccountsRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/service-accounts',
  component: () => <OrganizationSettingsPage section="retired" />,
});

const settingsFallbackRoute = createRoute({
  getParentRoute: () => consoleRoute,
  path: 'settings/$setting',
  component: () => <OrganizationSettingsPage />,
});

const routeTree = rootRoute.addChildren([
  platformAdminRoute.addChildren([
    platformOrganizationsRoute,
    platformOrganizationDetailRoute,
    platformAdministratorsRoute,
    platformSkillsRoute,
    platformOAuthRoute,
  ]),
  loginRoute,
  invitationsRoute,
  protectedRoute.addChildren([
    consoleRoute.addChildren([
      dashboardRoute,
      dashboardAliasRoute,
      workbenchRoute,
      workbenchPromptRoute,
      playgroundRoute,
      workspacePlaygroundRoute,
      filesRoute,
      workspaceFilesRoute,
      workspaceFileDetailRoute,
      llmModelsAliasRoute,
      skillsRoute,
      skillNewRoute,
      skillDetailRoute,
      workspaceSkillsRoute,
      workspaceSkillNewRoute,
      workspaceSkillDetailRoute,
      batchesRoute,
      workspaceBatchesRoute,
      workspaceLLMModelsRoute,
      mcpServersRoute,
      workspaceMCPServersRoute,
      workspaceMCPServerNewRoute,
      workspaceMCPServerDetailRoute,
      apiKeysRoute,
      quickstartRoute,
      workspaceAgentQuickstartRoute,
      agentsRoute,
      evaluationsRoute,
      workspaceEvaluationsRoute,
      workspaceEvaluationTaskRoute,
      workspaceEvaluationDatasetRoute,
      agentCreateRoute,
      agentDetailRoute,
      workspaceAgentsRoute,
      workspaceAgentCreateRoute,
      workspaceAgentDetailRoute,
      sessionsRoute,
      workspaceSessionsRoute,
      workspaceSessionDetailRoute,
      observabilityRoute,
      workspaceObservabilityRoute,
      deploymentsRoute,
      workspaceDeploymentsRoute,
      workspaceDeploymentDetailRoute,
      environmentsRoute,
      workspaceEnvironmentsRoute,
      workspaceEnvironmentDetailRoute,
      channelsRoute,
      channelCreateRoute,
      channelDetailRoute,
      channelEditRoute,
      workspaceChannelsRoute,
      workspaceChannelCreateRoute,
      workspaceChannelDetailRoute,
      legacyWorkspaceChannelDetailRoute,
      workspaceChannelEditRoute,
      identitiesRoute,
      workspaceIdentitiesRoute,
      credentialVaultsRoute,
      workspaceCredentialVaultsRoute,
      workspaceCredentialVaultDetailRoute,
      memoryStoresRoute,
      workspaceMemoryStoresRoute,
      workspaceMemoryStoreDetailRoute,
      dreamsRoute,
      workspaceDreamsRoute,
      usageRoute,
      usageCacheRoute,
      usageLimitsRoute,
      cachingRoute,
      rateLimitsRoute,
      costRoute,
      workspaceCostRoute,
      logsRoute,
      workspaceLogsRoute,
      claudeCodeUsageRoute,
      claudeCodeSettingsRoute,
      limitsRoute,
      membersRoute,
      billingRoute,
      serviceAccountsRoute,
      privacyControlsRoute,
      securityRoute,
      webhooksRoute,
      telemetryRoute,
      settingsWorkspaceMcpTunnelsRoute,
      settingsWorkspaceMcpTunnelDetailRoute,
      tagsRoute,
      settingsWorkspaceKeysRoute,
      settingsWorkspaceLLMRoute,
      settingsLLMRoute,
      settingsOrganizationLLMRoute,
      settingsWorkspaceWebhooksRoute,
      settingsWorkspaceTelemetryRoute,
      settingsCostRoute,
      settingsFallbackRoute,
      settingsServiceAccountsRoute,
      settingsMembersRoute,
      settingsLimitsRoute,
      settingsBillingRoute,
      settingsOrganizationRoute,
    ]),
  ]),
]);

export const router = createRouter({ routeTree });

declare module '@tanstack/react-router' {
  interface Register {
    router: typeof router;
  }
}
