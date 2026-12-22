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

export type ContextReading = {
  used: number;
  capacity: number;
  system_tokens: number;
  tools_tokens: number;
  message_tokens: number;
};

export function latestSessionUsage(events: QuickstartSessionEvent[], sessionUsage: unknown) {
  let lastUsage: unknown;
  const requests = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 };
  for (const event of events) {
    if (event.type === 'session.usage' && event.usage) lastUsage = event.usage;
    if (event.type !== 'span.model_request_end' || !event.model_usage) continue;
    const request = parseSessionUsage(event.model_usage);
    requests.input += request.input;
    requests.output += request.output;
    requests.cacheRead += request.cacheRead;
    requests.cacheWrite += request.cacheWrite;
  }

  const detail = parseSessionUsage(sessionUsage);
  const snapshot = parseSessionUsage(lastUsage);
  const detailTotal = tokenReading(detail)?.total ?? 0;
  const eventTotal = tokenReading(snapshot)?.total ?? 0;
  const useEvent = eventTotal >= detailTotal && eventTotal > 0;
  const usage = useEvent ? snapshot : detail;
  const source = objectRecord(useEvent ? lastUsage : sessionUsage);
  if (
    source.cache_creation_input_tokens == null &&
    requests.input === usage.input &&
    requests.output === usage.output &&
    requests.cacheRead === usage.cacheRead
  ) {
    usage.cacheWrite = Math.max(usage.cacheWrite, requests.cacheWrite);
  }
  return tokenReading(usage) ? usage : undefined;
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
