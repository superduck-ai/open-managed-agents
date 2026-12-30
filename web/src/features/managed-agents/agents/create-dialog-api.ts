import { anthropicApi, anthropicBetaApi } from '../../../shared/api/anthropic';
import { exactAgentIdPattern, listAgents, retrieveAgent, searchAgentsByName } from '../api';
import { type AgentApiResponse } from '../types';
import { type AgentModelOption, type AgentSkillOption } from './create-dialog-model';
import { parseModelEffort } from './model-effort';
import { loadMcpDirectoryServers } from './tools/api';

type ModelsResponse = {
  data?: Array<{ id?: string; display_name?: string; api_backend?: string; oma_effort?: unknown }>;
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

export async function listCreateAgentModels(workspaceId: string, signal?: AbortSignal): Promise<AgentModelOption[]> {
  const response = (await anthropicApi.models.list({ limit: 1000 }, workspaceId, signal)) as ModelsResponse;
  return (response.data ?? []).flatMap((model): AgentModelOption[] => {
    if (!model.id) {
      return [];
    }
    const effort = parseModelEffort(model.oma_effort);
    return [
      {
        id: model.id,
        displayName: model.display_name || model.id,
        ...(effort ? { effort } : {}),
      },
    ];
  });
}

export async function listCreateAgentSkills(workspaceId: string, signal?: AbortSignal): Promise<AgentSkillOption[]> {
  const rows: AgentSkillOption[] = [];
  let page: string | undefined;
  const seenPages = new Set<string>();
  while (true) {
    signal?.throwIfAborted();
    const response = (await anthropicBetaApi.skills.list(
      { limit: 100, ...(page ? { page } : {}) },
      workspaceId,
      signal,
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
