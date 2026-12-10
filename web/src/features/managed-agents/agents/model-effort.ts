import { z } from 'zod';

export const agentEffortLevels = ['low', 'medium', 'high', 'xhigh', 'max'] as const;

export type AgentEffortLevel = (typeof agentEffortLevels)[number];

export const agentEffortSchema = z.union([
  z.enum(agentEffortLevels),
  z.object({ type: z.enum(agentEffortLevels) }).strict(),
]);

export type AgentModelDraft =
  | string
  | {
      id: string;
      speed?: string;
      effort?: AgentEffortLevel | { type: AgentEffortLevel } | null;
    };

export function agentEffortLevel(value: unknown): AgentEffortLevel | undefined {
  if (typeof value === 'string' && isAgentEffortLevel(value)) {
    return value;
  }
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return undefined;
  }
  if (!('type' in value) || typeof value.type !== 'string' || !isAgentEffortLevel(value.type)) {
    return undefined;
  }
  return value.type;
}

export function agentModelEffort(model: unknown): AgentEffortLevel | undefined {
  if (!model || typeof model !== 'object' || Array.isArray(model) || !('effort' in model)) {
    return undefined;
  }
  return agentEffortLevel(model.effort);
}

export function normalizeAgentModel(model: AgentModelDraft): AgentModelDraft {
  if (typeof model === 'string') {
    return model;
  }
  const effort = agentEffortLevel(model.effort);
  return {
    id: model.id,
    ...(model.speed ? { speed: model.speed } : {}),
    ...(effort ? { effort: { type: effort } } : {}),
  };
}

export type AgentEffortCatalog = Partial<
  Record<'messages' | 'chat_completions' | 'responses', readonly AgentEffortLevel[]>
>;

export function effortChoices(
  catalogLevels: readonly AgentEffortLevel[] | undefined,
  stored: AgentEffortLevel | undefined,
): AgentEffortLevel[] {
  const listed = catalogLevels ? [...catalogLevels] : [];
  if (stored && !listed.includes(stored)) {
    return [...listed, stored];
  }
  return listed;
}

export function modelOptionKeepsEffort(
  option: { efforts?: readonly AgentEffortLevel[]; effortsKnown?: boolean },
  stored: AgentEffortLevel | undefined,
): boolean {
  if (!stored) {
    return false;
  }
  if (option.effortsKnown === false) {
    return true;
  }
  return option.efforts?.includes(stored) ?? false;
}

export function catalogEffortsFor(
  modelID: string,
  backend: string | undefined,
  catalog: ReadonlyMap<string, AgentEffortCatalog>,
): AgentEffortLevel[] | undefined {
  if (backend !== 'messages' && backend !== 'chat_completions' && backend !== 'responses') {
    return undefined;
  }
  const direct = catalog.get(modelID);
  const slash = modelID.indexOf('/');
  const entry = direct ?? (slash < 0 ? undefined : catalog.get(modelID.slice(slash + 1)));
  const levels = entry?.[backend];
  return levels?.length ? [...levels] : undefined;
}

export function updateAgentModelEffort(model: AgentModelDraft, effort: AgentEffortLevel | null): AgentModelDraft {
  const id = typeof model === 'string' ? model : model.id;
  const speed = typeof model === 'string' ? undefined : model.speed;
  if (!effort && !speed) {
    return id;
  }
  return {
    id,
    ...(speed ? { speed } : {}),
    ...(effort ? { effort: { type: effort } } : {}),
  };
}

const effortLabels = {
  low: 'Low',
  medium: 'Medium',
  high: 'High',
  xhigh: 'Extra high',
  max: 'Max',
} as const;

export function modelEffortLabel(msg: (id: string, defaultMessage: string) => string, level: AgentEffortLevel) {
  return msg(`managedAgents.agents.modelEffort.${level}`, effortLabels[level]);
}

function isAgentEffortLevel(value: string): value is AgentEffortLevel {
  return agentEffortLevels.some((level) => level === value);
}
