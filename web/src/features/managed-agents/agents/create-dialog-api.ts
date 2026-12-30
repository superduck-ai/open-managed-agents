import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { exactAgentIdPattern, listAgents, retrieveAgent, searchAgentsByName } from '../api';
import { type AgentApiResponse } from '../types';
import { type AgentSkillOption } from './create-dialog-model';
import { listCreateAgentModels } from './create-dialog-models';
import { loadMcpDirectoryServers } from './tools/api';

type SkillsResponse = {
  data?: Array<{
    id?: string;
    display_title?: string;
    latest_version?: string;
    source?: string;
  }>;
  next_page?: string | null;
};

export { listCreateAgentModels };

const MAX_CREATE_AGENT_SKILL_PAGES = 10;

export async function listCreateAgentSkills(workspaceId: string, signal?: AbortSignal): Promise<AgentSkillOption[]> {
  const rows: AgentSkillOption[] = [];
  let page: string | undefined;
  let pageCount = 0;
  const seenPages = new Set<string>();
  while (pageCount < MAX_CREATE_AGENT_SKILL_PAGES) {
    signal?.throwIfAborted();
    const response = (await anthropicBetaApi.skills.list(
      { limit: 100, ...(page ? { page } : {}) },
      workspaceId,
      signal,
    )) as SkillsResponse;
    pageCount += 1;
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
