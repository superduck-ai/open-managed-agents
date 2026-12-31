import { loadBuilderCapabilities, builderCapabilityDirectory } from './capabilities';
import { fetchMcpDirectoryServers } from '../../agents/tools/api';
import { listOrganizationLLMProviders } from '../../../llm-providers/api';
import { listCreateAgentSkills } from '../../agents/create-dialog-api';
import { loadQuickstartAgents, loadQuickstartEnvironmentsPage } from '../api';

export async function loadBuilderCatalog(orgUuid: string, workspaceId: string, signal?: AbortSignal) {
  signal?.throwIfAborted();
  const [agents, environmentsPage, skills, providers] = await Promise.all([
    loadQuickstartAgents(workspaceId, signal),
    loadQuickstartEnvironmentsPage(workspaceId, undefined, signal),
    listCreateAgentSkills(workspaceId, signal),
    listOrganizationLLMProviders(orgUuid, signal),
  ]);
  const capabilities = await loadBuilderCapabilities(orgUuid, workspaceId, agents, signal);
  const metadata = capabilities.length ? await fetchMcpDirectoryServers(signal).catch(() => []) : [];
  signal?.throwIfAborted();
  const directory = builderCapabilityDirectory(capabilities, metadata);
  return {
    agents,
    environments: environmentsPage.environments,
    environmentsNextPage: environmentsPage.nextPage,
    capabilities,
    directory,
    skills,
    providers,
  };
}

export type BuilderCatalog = Omit<Awaited<ReturnType<typeof loadBuilderCatalog>>, 'environmentsNextPage'> & {
  environmentsNextPage?: string | null;
};
