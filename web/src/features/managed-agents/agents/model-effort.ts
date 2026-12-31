import * as z from 'zod';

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

export type AgentModelEffort = { status: 'supported'; levels: AgentEffortLevel[] } | { status: 'unknown' };

export function parseModelEffort(value: unknown): AgentModelEffort | undefined {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return undefined;
  }
  const status = 'status' in value ? value.status : undefined;
  if (status === 'unknown') {
    return { status: 'unknown' };
  }
  if (status !== 'supported' || !('levels' in value) || !Array.isArray(value.levels)) {
    return undefined;
  }
  const levels: AgentEffortLevel[] = [];
  for (const item of value.levels) {
    const parsed = agentEffortLevel(item);
    if (parsed && !levels.includes(parsed)) {
      levels.push(parsed);
    }
  }
  return levels.length ? { status: 'supported', levels } : undefined;
}

export function effortChoices(
  effort: AgentModelEffort | undefined,
  stored: AgentEffortLevel | undefined,
): AgentEffortLevel[] {
  if (effort?.status === 'unknown') {
    return [...agentEffortLevels];
  }
  const listed = effort?.status === 'supported' ? [...effort.levels] : [];
  if (stored && !listed.includes(stored)) {
    return [...listed, stored];
  }
  return listed;
}

export function isUnsupportedStoredEffort(
  effort: AgentModelEffort | undefined,
  stored: AgentEffortLevel | undefined,
): boolean {
  return Boolean(stored && effort?.status === 'supported' && !effort.levels.includes(stored));
}

export function modelOptionKeepsEffort(
  option: { effort?: AgentModelEffort },
  stored: AgentEffortLevel | undefined,
): boolean {
  if (!stored) {
    return false;
  }
  if (!option.effort || option.effort.status === 'unknown') {
    return true;
  }
  return option.effort.levels.includes(stored);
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
