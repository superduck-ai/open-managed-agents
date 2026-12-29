import { archiveAgent } from '../api';
import type { AgentApiResponse } from '../types';
import { errorMessage } from '../utils';

export async function archiveAgentBatch(agentIds: string[], workspaceId: string) {
  const results = await Promise.allSettled(agentIds.map((id) => archiveAgent(id, workspaceId)));
  const archivedIds: string[] = [];
  const archivedAgents: AgentApiResponse[] = [];
  const errors: string[] = [];
  results.forEach((result, index) => {
    if (result.status === 'fulfilled') {
      archivedIds.push(agentIds[index]);
      if (result.value && typeof result.value === 'object' && 'id' in result.value) {
        archivedAgents.push(result.value);
      }
    } else {
      errors.push(errorMessage(result.reason));
    }
  });
  return { archivedIds, archivedAgents, error: [...new Set(errors)].join('; ') || null };
}
