import type { LLMProvider } from '../../llm-providers/api';
import { qualifiedModelId } from '../../llm-providers/catalog';
import type { QuickstartSessionEvent } from '../types';
import { objectRecord, optionalNumericValueFromKeys } from '../utils';

export type SessionUsage = {
  activeMilliseconds?: number;
  cacheRead: number;
  cacheWrite: number;
  input: number;
  output: number;
  webSearches: number;
};

export function parseSessionUsage(value: unknown): SessionUsage {
  const usage = objectRecord(value);
  const cacheCreation = objectRecord(usage.cache_creation);
  const serverToolUse = objectRecord(usage.server_tool_use);
  return {
    activeMilliseconds: optionalNumericValueFromKeys(usage, ['session_active_milliseconds']),
    cacheRead: optionalNumericValueFromKeys(usage, ['cache_read_input_tokens']) ?? 0,
    cacheWrite:
      optionalNumericValueFromKeys(usage, ['cache_creation_input_tokens']) ??
      (optionalNumericValueFromKeys(cacheCreation, ['ephemeral_5m_input_tokens']) ?? 0) +
        (optionalNumericValueFromKeys(cacheCreation, ['ephemeral_1h_input_tokens']) ?? 0),
    input: optionalNumericValueFromKeys(usage, ['input_tokens']) ?? 0,
    output: optionalNumericValueFromKeys(usage, ['output_tokens']) ?? 0,
    webSearches: optionalNumericValueFromKeys(serverToolUse, ['web_search_requests']) ?? 0,
  };
}

export function sessionModelId(model: unknown) {
  const id = typeof model === 'string' ? model : objectRecord(model).id;
  return typeof id === 'string' ? id.trim() : '';
}

export function sessionComposerModel(agent: unknown, events: QuickstartSessionEvent[]) {
  for (let i = events.length - 1; i >= 0; i--) {
    const event = events[i];
    if (event.type !== 'span.model_request_start' && event.type !== 'span.model_request_end') continue;
    const model = sessionModelId(event.model);
    if (model) return model;
  }
  return sessionModelId(objectRecord(agent).model);
}

export function resolveSessionModel(providers: Pick<LLMProvider, 'slug' | 'models'>[], id: string) {
  const matches = [];
  for (const provider of providers) {
    for (const model of provider.models) {
      if (qualifiedModelId(provider.slug, model.id) === id) return model;
      if (model.id === id) matches.push(model);
    }
  }
  return matches.length === 1 ? matches[0] : undefined;
}

export function lastPrompt(events: QuickstartSessionEvent[], model: string) {
  for (let i = events.length - 1; i >= 0; i--) {
    const event = events[i];
    if (event.type === 'agent.thread_context_compacted') return null;
    if (event.type !== 'span.model_request_end' || event.is_error === true) continue;
    if (sessionModelId(event.model) !== model) return null;
    const raw = objectRecord(event.model_usage);
    if (optionalNumericValueFromKeys(raw, ['input_tokens']) === undefined) return null;
    const { input, cacheRead, cacheWrite } = parseSessionUsage(raw);
    const used = input + cacheRead + cacheWrite;
    if (!used || ![input, cacheRead, cacheWrite, used].every(isTokenCount)) return null;
    return { used, cacheRead };
  }
  return null;
}

export type ContextReading = NonNullable<ReturnType<typeof contextReading>>;

export function contextReading(prompt: ReturnType<typeof lastPrompt>, capacity?: number) {
  if (!prompt || !capacity || !Number.isSafeInteger(capacity) || capacity < 0) return null;
  const { used, cacheRead } = prompt;
  return {
    used,
    capacity,
    cacheRead,
    otherInput: used - cacheRead,
    percent: Math.min(100, (used / capacity) * 100),
    free: Math.max(0, capacity - used),
  };
}

export function latestSessionUsage(events: QuickstartSessionEvent[], sessionUsage: unknown) {
  const detail = parseSessionUsage(sessionUsage);
  const detailTotal = tokenReading(detail)?.total ?? 0;
  for (let i = events.length - 1; i >= 0; i--) {
    if (events[i].type !== 'session.usage' || !events[i].usage) continue;
    const snapshot = parseSessionUsage(events[i].usage);
    const tokens = tokenReading(snapshot);
    if (tokens && tokens.total >= detailTotal) return snapshot;
    break;
  }
  return detailTotal ? detail : undefined;
}

function isTokenCount(value: number) {
  return Number.isSafeInteger(value) && value >= 0;
}

export function tokenReading({ input, output, cacheRead, cacheWrite }: SessionUsage) {
  const prompt = input + cacheRead + cacheWrite;
  const total = prompt + output;
  if (!total || ![input, output, cacheRead, cacheWrite, total].every(isTokenCount)) return null;
  return { total, hit: prompt ? Math.round((cacheRead / prompt) * 100) : null };
}

export function compactTokens(value: number) {
  if (value < 1000) return String(value);
  const millions = value >= 999950;
  const count = value / (millions ? 1000000 : 1000);
  return `${Number(count.toFixed(1))}${millions ? 'M' : 'K'}`;
}
