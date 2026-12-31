import { assertBuilderCapabilities, builderAgentSummaries } from './capabilities';
import { retrieveAgent } from '../../api';
import { loadQuickstartAgents } from '../api';
import { assertEnvironmentPackages, requiredEnvironmentPackages } from './environmentRequirements';
import * as z from 'zod';
import {
  authenticationServers,
  loadBuilderVaults,
  missingBuilderCredentials,
  selectBuilderEnvironment,
  type BuilderCatalog,
} from './api';
import { builderNextStep, invalidateBuilderTest, type BuilderState, type BuilderTool } from './model';
import { proposedAgentConfig, validateBuilderTool, environmentInputSchema, validatedDeployment } from './tools';
import { stableStringify } from '../quickstartContext';

export type BuilderVaultOption = { id: string; name: string; covered: string[] };
export type PreparedTool = {
  result?: unknown;
  patch?: Partial<BuilderState>;
  gate?: boolean;
  vaults?: BuilderVaultOption[];
};
type ToolContext = {
  state: BuilderState;
  tool: BuilderTool;
  catalog: BuilderCatalog;
  models: string[];
  workspaceId: string;
  signal?: AbortSignal;
};
function savedResources(state: BuilderState) {
  if (!state.agent || !state.environment) throw new Error('Save the agent and choose an environment first.');
}
function beforeTest(state: BuilderState) {
  if (state.sessionID && !state.testClosed)
    throw new Error('End the current test before changing its configuration or dependencies.');
}
async function vaultOptions(context: ToolContext) {
  const servers = authenticationServers(context.state.savedConfig ?? context.state.config, context.catalog);
  if (!servers.length) throw new Error('No configured MCP server needs credentials. Skip the vault flow.');
  return loadBuilderVaults(context.workspaceId, servers, context.signal);
}
const handlers: Record<string, (context: ToolContext) => Promise<PreparedTool> | PreparedTool> = {
  ask_user_questions: () => ({ gate: true }),
  build_agent_config: ({ state, tool, models, catalog }) => {
    beforeTest(state);
    const config = proposedAgentConfig(tool, state, models);
    assertBuilderCapabilities(config, catalog.capabilities);
    for (const skill of config.skills)
      if (!catalog.skills.some((option) => option.id === skill.skill_id))
        throw new Error('The proposed skill is not available in this workspace.');
    if (state.agent && stableStringify(config) === stableStringify(state.savedConfig))
      return { result: 'Configuration is unchanged; no new version was created.', patch: { config } };
    return { gate: true, patch: { config } };
  },
  list_agents: async ({ workspaceId, signal }) => ({
    result: builderAgentSummaries(await loadQuickstartAgents(workspaceId, signal)),
  }),
  read_agent: async ({ tool, workspaceId, signal }) => {
    const agent = await retrieveAgent(String(tool.input.agent_id), workspaceId, undefined, signal);
    if (agent.archived_at) throw new Error('This agent is archived.');
    return {
      result: {
        reference_agent: {
          id: agent.id,
          version: agent.version,
          name: agent.name,
          description: agent.description,
          system: agent.system,
          model: agent.model,
          skills: agent.skills,
        },
        reuse:
          'Reference only. Propose a new agent for confirmation; do not inherit credentials, sessions or tool permissions.',
      },
    };
  },
  list_capabilities: ({ catalog }) => ({
    result: {
      servers: catalog.capabilities,
      authorization: 'Not verified for this session. Discovery is not an execution result.',
    },
  }),
  list_environments: ({ catalog }) => ({
    result: {
      has_more: Boolean(catalog.environmentsNextPage),
      environments: catalog.environments
        .filter((environment) => !environment.archived_at)
        .map((environment) => ({ id: environment.id, name: environment.name, config: environment.config })),
    },
  }),
  pick_environment: ({ state }) => {
    beforeTest(state);
    if (!state.agent) throw new Error('Save the agent first.');
    return { gate: true };
  },
  create_environment: async ({ state, tool, workspaceId, signal }) => {
    beforeTest(state);
    if (!state.agent) throw new Error('Save the agent first.');
    const input = environmentInputSchema.parse(tool.input);
    const requirements = requiredEnvironmentPackages(state.savedConfig ?? state.config);
    if (!input.reuse_environment_id) {
      assertEnvironmentPackages(input.config, requirements);
      return { gate: true };
    }
    const environment = await selectBuilderEnvironment(input.reuse_environment_id, workspaceId, requirements, signal);
    return {
      result: { ...environment, runtime_verified: false, selected: true },
      patch: { ...invalidateBuilderTest(state), environment },
    };
  },
  list_vaults: async (context) => ({ result: await vaultOptions(context) }),
  pick_vault: async (context) => {
    beforeTest(context.state);
    return { gate: true, vaults: await vaultOptions(context) };
  },
  select_vault: async (context) => {
    beforeTest(context.state);
    const vaults = await vaultOptions(context);
    const ids = z.array(z.string()).parse(context.tool.input.vault_ids);
    if (ids.some((id) => !vaults.some((vault) => vault.id === id)))
      throw new Error('A selected vault is not available in this workspace.');
    return { gate: true, vaults };
  },
  create_vault: (context) => {
    beforeTest(context.state);
    savedResources(context.state);
    if (!authenticationServers(context.state.config, context.catalog).length)
      throw new Error('No configured service requires a vault.');
    return { gate: true };
  },
  create_vault_credential: async ({ state, tool, catalog, workspaceId, signal }) => {
    beforeTest(state);
    if (!state.vaults.some((vault) => vault.id === tool.input.vault_id))
      throw new Error('Choose this vault before adding its credential.');
    const required = authenticationServers(state.savedConfig ?? state.config, catalog);
    const server = required.find((item) => item.name === tool.input.mcp_server_name);
    if (!server) throw new Error('This configured service does not require a credential.');
    const missing = await missingBuilderCredentials(
      { ...state, skippedServers: state.skippedServers.filter((url) => url !== server.url) },
      catalog,
      workspaceId,
      signal,
    );
    return missing.some((item) => item.url === server.url)
      ? { gate: true }
      : { result: `Credentials already cover ${server.name}.` };
  },
  agent_ready: async ({ state, tool, catalog, workspaceId, signal }) => {
    savedResources(state);
    if (stableStringify(state.config) !== stableStringify(state.savedConfig))
      throw new Error('Save or discard the proposed agent changes before testing.');
    await selectBuilderEnvironment(
      state.environment!.id,
      workspaceId,
      requiredEnvironmentPackages(state.savedConfig ?? state.config),
      signal,
    );
    const missing = await missingBuilderCredentials(state, catalog, workspaceId, signal);
    if (missing.length)
      throw new Error(
        `Choose a vault and authorize or explicitly skip these services: ${missing.map((server) => server.name).join(', ')}`,
      );
    if (state.sessionID && !state.testClosed)
      return { result: { session_id: state.sessionID, message: 'A test is already open. Wait for it to finish.' } };
    return { gate: true, patch: { suggestedMessage: String(tool.input.suggested_first_message) } };
  },
  await_test_run: ({ state, tool }) => {
    if (!state.sessionID) throw new Error('Call agent_ready and start a test first.');
    if (tool.input.until === 'first_message' && state.firstMessage)
      return { result: { session_id: state.sessionID, first_message: state.firstMessage } };
    if (tool.input.until === 'session_closed' && state.testClosed)
      return { result: state.testSummary || 'The test was closed. No transcript summary is available.' };
    return { gate: true };
  },
  offer_next_step: ({ state }) => {
    if (!state.agent)
      throw new Error(
        'No agent has been saved. Call build_agent_config to propose the configuration and wait for user confirmation before advancing.',
      );
    if (stableStringify(state.config) !== stableStringify(state.savedConfig))
      throw new Error('Save or discard the proposed configuration before advancing.');
    if (state.step !== 'agent' && !state.environment) throw new Error('Choose an environment before advancing.');
    if (state.step === 'session' && !state.testClosed)
      throw new Error('End the test and analyze its events before advancing.');
    if (state.step === 'deploy' && state.wantsSchedule && !state.deployment)
      throw new Error('Create the planned deployment, or withdraw the schedule, before advancing.');
    if (state.step === 'environment' && state.environment)
      return {
        result: 'Environment selected. Begin step 3: session. Wait for the user to start the test.',
        patch: { step: 'session' },
      };
    if (builderNextStep(state) === state.step) throw new Error('Already on the final step. Show integration instead.');
    return { gate: true };
  },
  flag_schedule_intent: ({ state, tool }) => ({
    result: 'Schedule intent recorded; this did not create a deployment.',
    patch: {
      wantsSchedule: tool.input.wants_schedule === true,
      ...(state.step === 'deploy' && !tool.input.wants_schedule ? { step: 'integrate' as const } : {}),
      ...(state.step === 'integrate' && tool.input.wants_schedule ? { step: 'deploy' as const } : {}),
    },
  }),
  create_deployment: async ({ state, tool }) => {
    beforeTest(state);
    savedResources(state);
    if (state.step !== 'deploy' || !state.wantsSchedule || !state.testClosed)
      throw new Error('Plan a schedule and finish the test before creating a deployment.');
    await validatedDeployment(tool);
    return { gate: true };
  },
  show_integration_exits: ({ state, tool }) => {
    savedResources(state);
    if (state.step !== 'integrate' || !state.testClosed)
      throw new Error('Finish testing and advance to integration first.');
    if (tool.input.agent_id && tool.input.agent_id !== state.agent?.id)
      throw new Error('Integration must use the saved agent.');
    if (tool.input.environment_id && tool.input.environment_id !== state.environment?.id)
      throw new Error('Integration must use the selected environment.');
    return { gate: true };
  },
};
export async function prepareBuilderTool(context: ToolContext): Promise<PreparedTool> {
  validateBuilderTool(context.tool);
  const handler = handlers[context.tool.name];
  if (!handler) throw new Error('Unsupported builder tool.');
  return handler(context);
}
