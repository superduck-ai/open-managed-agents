import { consoleApi } from '../../../shared/api/client';
import { type AgentModelOption } from './create-dialog-model';
import { parseModelEffort } from './model-effort-parse';

const MODEL_LIST_TIMEOUT_MS = 600_000;

type ModelsResponse = {
  data?: Array<{ id?: string; display_name?: string; api_backend?: string; oma_effort?: unknown }>;
};

export async function listCreateAgentModels(
  workspaceId: string,
  timeoutMs = MODEL_LIST_TIMEOUT_MS,
): Promise<AgentModelOption[]> {
  const headers: Record<string, string> = {
    'anthropic-version': '2023-06-01',
  };
  if (workspaceId) {
    headers['X-Workspace-ID'] = workspaceId;
  }
  const response = await consoleApi<ModelsResponse>('/v1/models?limit=1000', {
    headers,
    signal: AbortSignal.timeout(timeoutMs),
  });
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
