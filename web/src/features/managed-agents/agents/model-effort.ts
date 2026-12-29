import { z } from 'zod';
import {
  agentEffortLevel,
  agentEffortLevels,
  parseModelEffort,
  type AgentEffortLevel,
  type AgentModelEffort,
} from './model-effort-parse';

export { agentEffortLevel, agentEffortLevels, parseModelEffort, type AgentEffortLevel, type AgentModelEffort };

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
