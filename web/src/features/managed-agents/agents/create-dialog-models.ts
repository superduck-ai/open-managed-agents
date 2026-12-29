import { consoleApi } from '../../../shared/api/client';
import { type AgentModelOption } from './create-dialog-model';
import { parseModelEffort } from './model-effort-parse';

type ModelsResponse = {
  data?: Array<{ id?: string; display_name?: string; api_backend?: string; oma_effort?: unknown }>;
};

export async function listCreateAgentModels(workspaceId: string): Promise<AgentModelOption[]> {
  const response = await consoleApi<ModelsResponse>('/v1/models?limit=1000', {
    headers: { 'anthropic-version': '2023-06-01' },
    context: workspaceId ? { workspaceId } : undefined,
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
