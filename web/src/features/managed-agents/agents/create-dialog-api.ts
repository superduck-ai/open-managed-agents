import { anthropicApi, anthropicBetaApi } from '../../../shared/api/anthropic';
import { exactAgentIdPattern, listAgents, retrieveAgent, searchAgentsByName } from '../api';
import { type AgentApiResponse } from '../types';
import { type AgentModelOption, type AgentSkillOption } from './create-dialog-model';
import { parseModelEffort } from './model-effort';
import { loadMcpDirectoryServers } from './tools/api';

type ModelsResponse = {
  data?: Array<{ id?: string; display_name?: string; api_backend?: string; oma_effort?: unknown }>;
};

export type RawSkillItem = {
  id?: string;
  display_title?: string;
  latest_version?: string;
  source?: string;
};

export type RawSkillsPage = {
  data?: RawSkillItem[];
  next_page?: string | null;
};

export function toAgentSkillOption(skill: RawSkillItem): AgentSkillOption | null {
  if (!skill.id) {
    return null;
  }
  return {
    id: skill.id,
    displayTitle: skill.display_title || skill.id,
    latestVersion: skill.latest_version || 'latest',
    source: skill.source === 'anthropic' ? 'anthropic' : 'custom',
  };
}

export function mapAgentSkillOptions(items: readonly RawSkillItem[] | undefined): AgentSkillOption[] {
  return (items ?? []).flatMap((item) => {
    const option = toAgentSkillOption(item);
    return option ? [option] : [];
  });
}

export async function listCreateAgentModels(workspaceId: string): Promise<AgentModelOption[]> {
  const response = (await anthropicApi.models.list({ limit: 1000 }, workspaceId)) as ModelsResponse;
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

export async function listAgentSkillsPage(
  workspaceId: string,
  page: string | null,
  limit = 100,
): Promise<{ data: AgentSkillOption[]; next_page: string | null }> {
  const response = (await anthropicBetaApi.skills.list(
    { limit, ...(page ? { page } : {}) },
    workspaceId,
  )) as RawSkillsPage;
  return {
    data: mapAgentSkillOptions(response.data),
    next_page: response.next_page ?? null,
  };
}

export async function walkAgentSkillsCatalog(
  workspaceId: string,
  options?: {
    fetchPage?: (page: string | null) => Promise<{ data: AgentSkillOption[]; next_page: string | null }>;
    onPage?: (items: AgentSkillOption[]) => boolean | void;
  },
): Promise<AgentSkillOption[]> {
  const rows: AgentSkillOption[] = [];
  const fetchPage = options?.fetchPage ?? ((cursor: string | null) => listAgentSkillsPage(workspaceId, cursor, 100));
  let page: string | null = null;
  const seenPages = new Set<string>();
  while (true) {
    const response = await fetchPage(page);
    rows.push(...response.data);
    if (options?.onPage?.(response.data)) {
      break;
    }
    const nextPage = response.next_page || null;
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

export function listCreateAgentSkills(workspaceId: string): Promise<AgentSkillOption[]> {
  return walkAgentSkillsCatalog(workspaceId);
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
