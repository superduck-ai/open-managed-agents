import { anthropicBetaApi } from '../../../shared/api/anthropic';
import { listAgents } from '../api';
import type { AgentApiResponse, PageCursor } from '../types';
import type { Channel } from './api';

export type WorkspaceChannel = Channel & {
  agentId: string;
  agentName: string;
  environmentId: string | null;
};

export type WorkspaceChannelList = {
  channels: WorkspaceChannel[];
  incomplete: boolean;
  truncated: boolean;
};

type WorkspaceChannelPayload = Channel & {
  agent_id?: string;
  agent_name?: string;
  environment_id?: string | null;
};

type WorkspaceChannelResponse = {
  data?: WorkspaceChannelPayload[];
  incomplete?: boolean;
  truncated?: boolean;
};

const agentPageLimit = 100;
const maxWorkspaceAgentPages = 10;

export async function listAllWorkspaceAgents(workspaceId: string, signal?: AbortSignal): Promise<AgentApiResponse[]> {
  const agents: AgentApiResponse[] = [];
  const seenPages = new Set<string>();
  let page: PageCursor = null;
  let pageCount = 0;
  do {
    signal?.throwIfAborted();
    const response = await listAgents(
      workspaceId,
      page ?? undefined,
      { status: 'active', created: 'all' },
      agentPageLimit,
      signal,
    );
    agents.push(...(response.data ?? []));
    pageCount += 1;
    const nextPage = response.next_page ?? null;
    if (!nextPage || pageCount >= maxWorkspaceAgentPages || seenPages.has(nextPage)) {
      break;
    }
    seenPages.add(nextPage);
    page = nextPage;
  } while (page);
  return agents;
}

export async function listWorkspaceChannels(workspaceId: string): Promise<WorkspaceChannelList> {
  const response: WorkspaceChannelResponse = await anthropicBetaApi.channels.list(workspaceId);
  return {
    channels: (response.data ?? []).map(toWorkspaceChannel),
    incomplete: Boolean(response.incomplete),
    truncated: Boolean(response.truncated),
  };
}

function toWorkspaceChannel(row: WorkspaceChannelPayload): WorkspaceChannel {
  const agentId = row.agent_id ?? '';
  return {
    ...row,
    agentId,
    agentName: row.agent_name || agentId,
    environmentId: row.environment_id ?? null,
  };
}
