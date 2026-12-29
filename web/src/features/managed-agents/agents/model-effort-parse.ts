export const agentEffortLevels = ['low', 'medium', 'high', 'xhigh', 'max'] as const;

export type AgentEffortLevel = (typeof agentEffortLevels)[number];

export type AgentModelEffort = { status: 'supported'; levels: AgentEffortLevel[] } | { status: 'unknown' };

function isAgentEffortLevel(value: string): value is AgentEffortLevel {
  return agentEffortLevels.some((level) => level === value);
}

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
