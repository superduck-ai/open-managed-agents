import { anthropicApi, anthropicBetaApi } from '../../../shared/api/anthropic';
import { listModelCapabilities } from '../../llm-providers/api';
import { exactAgentIdPattern, listAgents, retrieveAgent, searchAgentsByName } from '../api';
import { type AgentApiResponse } from '../types';
import { type AgentModelOption, type AgentSkillOption } from './create-dialog-model';
import { agentEffortLevel, catalogEffortsFor, type AgentEffortCatalog } from './model-effort';
import { loadMcpDirectoryServers } from './tools/api';

type ModelsResponse = {
  data?: Array<{ id?: string; display_name?: string; api_backend?: string }>;
};

type SkillsResponse = {
  data?: Array<{
    id?: string;
    display_title?: string;
    latest_version?: string;
    source?: string;
  }>;
  next_page?: string | null;
};

type EffortCatalogLoad = { known: true; catalog: Map<string, AgentEffortCatalog> } | { known: false };

export async function listCreateAgentModels(workspaceId: string, orgUuid?: string): Promise<AgentModelOption[]> {
  const [response, effortCatalog] = await Promise.all([
    anthropicApi.models.list({ limit: 1000 }, workspaceId) as Promise<ModelsResponse>,
    modelEffortCatalog(orgUuid),
  ]);
  return (response.data ?? []).flatMap((model): AgentModelOption[] => {
    if (!model.id) {
      return [];
    }
    if (!effortCatalog.known) {
      return [{ id: model.id, displayName: model.display_name || model.id, effortsKnown: false }];
    }
    const optionEfforts = catalogEffortsFor(model.id, model.api_backend, effortCatalog.catalog);
    return [
      {
        id: model.id,
        displayName: model.display_name || model.id,
        ...(optionEfforts ? { efforts: optionEfforts } : {}),
      },
    ];
  });
}

async function modelEffortCatalog(orgUuid: string | undefined): Promise<EffortCatalogLoad> {
  if (!orgUuid) {
    return { known: true, catalog: new Map() };
  }
  try {
    const response = await listModelCapabilities(orgUuid);
    const catalog = new Map<string, AgentEffortCatalog>();
    for (const model of response.models) {
      const entry = effortCatalogEntry(model.efforts);
      if (entry) {
        catalog.set(model.id, entry);
      }
    }
    return { known: true, catalog };
  } catch {
    return { known: false };
  }
}

function effortCatalogEntry(
  efforts: Partial<Record<'messages' | 'chat_completions' | 'responses', readonly string[]>> | undefined,
): AgentEffortCatalog | undefined {
  if (!efforts) {
    return undefined;
  }
  const entry: AgentEffortCatalog = {};
  for (const backend of ['messages', 'chat_completions', 'responses'] as const) {
    const levels = (efforts[backend] ?? []).flatMap((level) => {
      const parsed = agentEffortLevel(level);
      return parsed ? [parsed] : [];
    });
    if (levels.length) {
      entry[backend] = levels;
    }
  }
  return Object.keys(entry).length ? entry : undefined;
}

export async function listCreateAgentSkills(workspaceId: string): Promise<AgentSkillOption[]> {
  const rows: AgentSkillOption[] = [];
  let page: string | undefined;
  const seenPages = new Set<string>();
  while (true) {
    const response = (await anthropicBetaApi.skills.list(
      { limit: 100, ...(page ? { page } : {}) },
      workspaceId,
    )) as SkillsResponse;
    for (const skill of response.data ?? []) {
      if (!skill.id) {
        continue;
      }
      rows.push({
        id: skill.id,
        displayTitle: skill.display_title || skill.id,
        latestVersion: skill.latest_version || 'latest',
        source: skill.source === 'anthropic' ? 'anthropic' : 'custom',
      });
    }
    const nextPage = response.next_page || undefined;
    if (!nextPage) {
      break;
    }
    if (seenPages.has(nextPage)) {
      throw new Error('Skills pagination returned a repeated cursor.');
    }
    seenPages.add(nextPage);
    page = nextPage;
  }
  return rows;
}

export async function searchCreateAgentSubagents(workspaceId: string, query: string): Promise<AgentApiResponse[]> {
  const normalizedQuery = query.trim();
  if (exactAgentIdPattern.test(normalizedQuery)) {
    try {
      const agent = await retrieveAgent(normalizedQuery, workspaceId);
      return agent.archived_at ? [] : [agent];
    } catch (error) {
      if ((error as { status?: number }).status === 404) {
        return [];
      }
      throw error;
    }
  }
  const response = normalizedQuery
    ? await searchAgentsByName(workspaceId, normalizedQuery, { created: 'all', status: 'active' })
    : await listAgents(workspaceId, undefined, { created: 'all', status: 'active' }, 100);
  return response.data.filter((agent) => !agent.archived_at);
}

export { loadMcpDirectoryServers };
