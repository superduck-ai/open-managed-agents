import {
  assertEnvironmentPackages,
  requiredEnvironmentPackages,
  type EnvironmentPackages,
} from './environmentRequirements';
import { z } from 'zod';
import { loadBuilderCapabilities, builderCapabilityDirectory } from './capabilities';
import { loadMcpDirectoryServers } from '../../agents/tools/api';
import { errorMessage } from '../../utils';
import { anthropicBetaApi } from '../../../../shared/api/anthropic';
import { listOrganizationLLMProviders } from '../../../llm-providers/api';
import { listCreateAgentSkills } from '../../agents/create-dialog-api';
import { createAgentDraftSchema, normalizeCreateAgentDraft } from '../../agents/create-dialog-model';
import { buildAgentUpdateInput } from '../../agentConfig';
import {
  createAgent,
  listAgents,
  updateAgentDetail,
  retrieveAgent,
  listManagedEntities,
  listVaultCredentials,
} from '../../api';
import type {
  AgentApiResponse,
  CreateAgentInput,
  EnvironmentApiResponse,
  VaultApiResponse,
  VaultCredentialApiResponse,
  DeploymentApiResponse,
} from '../../types';
import {
  allPages,
  allPagesWithMeta,
  loadBuilderWorkspaceResources,
  findQuickstartSession,
  createQuickstartSession,
} from '../api';
import { environmentInputSchema, validatedDeployment } from './tools';
import { invalidateBuilderTest, builderTestBinding, type BuilderState, type BuilderTool } from './model';

const BUILDER_MAX_SCAN_PAGES = 10;
const BUILDER_RECOVERY_MAX_PAGES = 100;

export async function loadBuilderCatalog(orgUuid: string, workspaceId: string, signal?: AbortSignal) {
  signal?.throwIfAborted();
  const [resources, skills, providers] = await Promise.all([
    loadBuilderWorkspaceResources(workspaceId, signal),
    listCreateAgentSkills(workspaceId, signal),
    listOrganizationLLMProviders(orgUuid, signal),
  ]);
  signal?.throwIfAborted();
  const capabilities = await loadBuilderCapabilities(orgUuid, workspaceId, resources.agents, signal);
  signal?.throwIfAborted();
  const metadata = capabilities.length ? await loadMcpDirectoryServers().catch(() => []) : [];
  const directory = builderCapabilityDirectory(capabilities, metadata);
  return { ...resources, capabilities, directory, skills, providers };
}
export type BuilderCatalog = Awaited<ReturnType<typeof loadBuilderCatalog>>;
export function builderBackend(model: string, catalog: BuilderCatalog) {
  const qualified = catalog.providers.find((provider) =>
    provider.models.some((item) => model === `${provider.id}/${item.id}` || model === `${provider.slug}/${item.id}`),
  );
  if (qualified) return qualified.api_backend;
  const candidates = catalog.providers.filter((provider) => provider.models.some((item) => model === item.id));
  if (candidates.length === 1) return candidates[0].api_backend;
  throw new Error('Unable to resolve the builder model provider. Refresh the model catalog.');
}
const mcpSchema = z.object({ name: z.string(), url: z.string() });
const credentialAuthSchema = z.object({ type: z.enum(['static_bearer', 'mcp_oauth']), mcp_server_url: z.string() });
export function authenticationServers(config: CreateAgentInput, catalog: BuilderCatalog) {
  return config.mcp_servers
    .map((server) => mcpSchema.parse(server))
    .filter((server) => !catalog.directory.some((entry) => entry.url === server.url && entry.authless === true));
}
export function credentialCovers(credential: VaultCredentialApiResponse, url: string) {
  const auth = credentialAuthSchema.safeParse(credential.auth);
  return !credential.archived_at && auth.success && auth.data.mcp_server_url === url;
}
export async function loadBuilderVaults(
  workspaceId: string,
  servers: Array<{ name: string; url: string }>,
  signal?: AbortSignal,
) {
  try {
    const vaults = await allPages<VaultApiResponse>(
      async (page) => {
        const response = await listManagedEntities('credential-vaults', workspaceId, page, { limit: 100 }, signal);
        return {
          ...response,
          data: response.data.filter((item): item is VaultApiResponse => item.type === 'vault' && !item.archived_at),
        };
      },
      { signal, maxPages: BUILDER_MAX_SCAN_PAGES },
    );
    return await Promise.all(
      vaults.map(async (vault) => {
        const credentials = await allPages((page) => listVaultCredentials(vault.id, workspaceId, page, signal), {
          signal,
          maxPages: BUILDER_MAX_SCAN_PAGES,
        });
        return {
          id: vault.id,
          name: vault.display_name,
          covered: servers
            .filter((server) => credentials.some((credential) => credentialCovers(credential, server.url)))
            .map((server) => server.name),
        };
      }),
    );
  } catch (cause) {
    if (signal?.aborted) throw cause;
    throw new BuilderCredentialReadError(cause);
  }
}
export async function missingBuilderCredentials(
  state: BuilderState,
  catalog: BuilderCatalog,
  workspaceId: string,
  signal?: AbortSignal,
) {
  const servers = authenticationServers(state.savedConfig ?? state.config, catalog);
  if (!servers.length) return [];
  try {
    const credentials = (
      await Promise.all(
        state.vaults.map((vault) =>
          allPages((page) => listVaultCredentials(vault.id, workspaceId, page, signal), {
            signal,
            maxPages: BUILDER_MAX_SCAN_PAGES,
          }),
        ),
      )
    ).flat();
    return servers.filter(
      (server) =>
        !state.skippedServers.includes(server.url) &&
        !credentials.some((credential) => credentialCovers(credential, server.url)),
    );
  } catch (cause) {
    if (signal?.aborted) throw cause;
    throw new BuilderCredentialReadError(cause);
  }
}
export function savedBuilderAgent(agent: AgentApiResponse) {
  const config = normalizeCreateAgentDraft(
    createAgentDraftSchema.parse({
      name: agent.name,
      description: agent.description,
      model: agent.model,
      system: agent.system,
      mcp_servers: agent.mcp_servers,
      tools: agent.tools,
      skills: agent.skills,
      metadata: agent.metadata,
      ...(agent.multiagent ? { multiagent: agent.multiagent } : {}),
    }),
  );
  return {
    agent: { id: agent.id, name: agent.name, version: agent.version },
    savedConfig: createAgentDraftSchema.parse(config),
    config: createAgentDraftSchema.parse(config),
  };
}
export function prepareBuilderAgent(state: BuilderState, operationId: string, workspaceId: string) {
  const config = createAgentDraftSchema.parse({
    ...state.config,
    metadata: { ...state.config.metadata, quickstart_operation_id: operationId },
  });
  const agent = state.agent;
  const update = agent ? buildAgentUpdateInput(agent.version, config) : null;
  return async () => {
    const saved =
      agent && update ? await updateAgentDetail(agent.id, update, workspaceId) : await createAgent(config, workspaceId);
    return { ...invalidateBuilderTest(state, true), ...savedBuilderAgent(saved), operation: null };
  };
}

export async function selectBuilderEnvironment(
  id: string,
  workspaceId: string,
  requirements: EnvironmentPackages = { type: 'packages' },
) {
  const environment = await anthropicBetaApi.environments.retrieve<EnvironmentApiResponse>(id, workspaceId);
  if (environment.archived_at) throw new Error('This environment is archived. Choose an active environment.');
  assertEnvironmentPackages(environment.config, requirements);
  return { id: environment.id, name: environment.name };
}
export function prepareBuilderEnvironment(
  tool: BuilderTool,
  operationId: string,
  workspaceId: string,
  requirements: EnvironmentPackages = { type: 'packages' },
) {
  const input = environmentInputSchema.parse(tool.input);
  assertEnvironmentPackages(input.config, requirements);
  return async () => {
    const environment = await anthropicBetaApi.environments.create<EnvironmentApiResponse>(
      {
        name: input.name,
        description: input.description ?? '',
        config: input.config,
        metadata: { quickstart_operation_id: operationId },
      },
      workspaceId,
    );
    assertEnvironmentPackages(environment.config, requirements);
    return { id: environment.id, name: environment.name };
  };
}
export function prepareBuilderVault(tool: BuilderTool, operationId: string, workspaceId: string) {
  const name = z.string().trim().min(1).parse(tool.input.name);
  return async () => {
    const vault = await anthropicBetaApi.vaults.create<VaultApiResponse>(
      { display_name: name, metadata: { quickstart_operation_id: operationId } },
      workspaceId,
    );
    return { id: vault.id, name: vault.display_name };
  };
}

export async function prepareBuilderSession(state: BuilderState, operationId: string, workspaceId: string) {
  if (!state.agent || !state.environment) throw new Error('Save an agent and choose an environment first.');
  await selectBuilderEnvironment(
    state.environment.id,
    workspaceId,
    requiredEnvironmentPackages(state.savedConfig ?? state.config),
  );
  const agent = state.agent;
  const environmentId = state.environment.id;
  const vaultIds = state.vaults.map((vault) => vault.id);
  return () =>
    createQuickstartSession(agent, environmentId, vaultIds, workspaceId, { quickstart_operation_id: operationId });
}
export async function prepareBuilderDeployment(
  state: BuilderState,
  tool: BuilderTool,
  operationId: string,
  workspaceId: string,
) {
  if (!state.agent || !state.environment || !state.testClosed)
    throw new Error('Finish the test before creating a deployment.');
  await selectBuilderEnvironment(
    state.environment.id,
    workspaceId,
    requiredEnvironmentPackages(state.savedConfig ?? state.config),
  );
  const input = validatedDeployment(tool);
  const agent = state.agent;
  const environmentId = state.environment.id;
  const vaultIds = state.vaults.map((vault) => vault.id);
  return async () => {
    const deployment = await anthropicBetaApi.deployments.create<DeploymentApiResponse>(
      {
        name: input.name,
        agent: { type: 'agent', id: agent.id, version: agent.version },
        environment_id: environmentId,
        vault_ids: vaultIds,
        resources: [],
        metadata: { quickstart_operation_id: operationId },
        initial_events: [{ type: 'user.message', content: [{ type: 'text', text: input.initial_message }] }],
        schedule: { type: 'cron', expression: input.cron_expression, timezone: input.timezone },
      },
      workspaceId,
    );
    return { id: deployment.id, name: deployment.name };
  };
}
const resourceIdentity = z
  .object({
    id: z.string(),
    name: z.string().optional(),
    display_name: z.string().optional(),
    metadata: z.record(z.string(), z.string()).optional(),
  })
  .passthrough();
export class BuilderOperationNotFoundError extends Error {}
function requireUniqueResult<T>(results: T[], message: string, truncated = false): T {
  if (!results.length) {
    if (truncated) {
      throw new Error('Unable to scan all workspace resources. Retry before abandoning.');
    }
    throw new BuilderOperationNotFoundError('No saved result found yet. Check again before retrying.');
  }
  if (results.length !== 1) throw new Error(message);
  return results[0];
}
export async function recoverBuilderOperation(state: BuilderState, workspaceId: string, signal?: AbortSignal) {
  const operation = state.operation;
  if (!operation) throw new Error('There is no pending operation.');
  if (operation.kind === 'agent') {
    const scan = state.agent
      ? { items: [await retrieveAgent(state.agent.id, workspaceId)], hasMore: false }
      : await allPagesWithMeta<AgentApiResponse>(
          (page) => listAgents(workspaceId, page, { created: 'all', status: 'active' }, 100, signal),
          { signal, maxPages: BUILDER_RECOVERY_MAX_PAGES },
        );
    const found = scan.items.filter((agent) => agent.metadata.quickstart_operation_id === operation.id);
    const saved = requireUniqueResult(found, 'Multiple saved results require review.', scan.hasMore);
    return { ...invalidateBuilderTest(state, true), ...savedBuilderAgent(saved), operation: null };
  }
  if (operation.kind === 'session') {
    const scan = await findQuickstartSession(operation.id, workspaceId, state.agent?.id ?? '', signal);
    const session = requireUniqueResult(
      scan.matches,
      'No unique saved session found yet. Check again before retrying.',
      scan.incomplete,
    );
    return {
      ...state,
      sessionID: session.id,
      sessionBinding: builderTestBinding(state),
      testClosed: false,
      firstMessage: '',
      testSummary: '',
      operation: null,
    };
  }
  const section =
    operation.kind === 'vault' ? 'credential-vaults' : operation.kind === 'deployment' ? 'deployments' : 'environments';
  const scan = await allPagesWithMeta(
    (page) => listManagedEntities(section, workspaceId, page, { includeArchived: true, limit: 100 }, signal),
    { signal, maxPages: BUILDER_RECOVERY_MAX_PAGES },
  );
  const matches = scan.items
    .map((item) => resourceIdentity.parse(item))
    .filter((item) => item.metadata?.quickstart_operation_id === operation.id);
  const saved = requireUniqueResult(
    matches,
    'No unique saved result found yet. Check again before retrying.',
    scan.hasMore,
  );
  const reference = { id: saved.id, name: saved.name ?? saved.display_name ?? saved.id };
  if (operation.kind === 'environment')
    return { ...invalidateBuilderTest(state), environment: reference, operation: null };
  if (operation.kind === 'deployment') return { ...state, deployment: reference, operation: null };
  return {
    ...invalidateBuilderTest(state),
    vaults: [...state.vaults.filter((vault) => vault.id !== reference.id), reference],
    operation: null,
  };
}

export class BuilderCredentialReadError extends Error {
  constructor(cause: unknown) {
    super(errorMessage(cause));
    this.name = 'BuilderCredentialReadError';
  }
}
