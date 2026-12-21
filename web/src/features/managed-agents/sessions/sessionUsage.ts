import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useWorkspace } from '@/shared/workspaces/context';
import { listModelCapabilities, listOrganizationLLMProviders, type LLMProvider } from '../../llm-providers/api';
import { qualifiedModelId } from '../../llm-providers/catalog';
import { modelCapabilityIndex, recommendedCapabilities } from '../../llm-providers/model-capabilities';
import type { QuickstartSessionEvent, SessionApiResponse } from '../types';
import { objectRecord } from '../utils';
import { sessionModelId, inspectorSessionUsage, type InspectorSessionUsage } from './sessionInspectorModel';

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
    if (!Number.isSafeInteger(raw.input_tokens)) return null;
    const { input, cacheRead, cacheWrite } = inspectorSessionUsage(raw);
    if (![input, cacheRead, cacheWrite].every((value) => Number.isSafeInteger(value) && value >= 0)) return null;
    const used = input + cacheRead + cacheWrite;
    if (!used || !Number.isSafeInteger(used)) return null;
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

export function useSessionContext(
  session: Pick<SessionApiResponse, 'agent'> | null,
  events: QuickstartSessionEvent[] = [],
) {
  const { orgUuid } = useWorkspace();
  const model = sessionComposerModel(session?.agent, events);
  const prompt = lastPrompt(events, model);
  const providers = useQuery({
    queryKey: ['console', 'llm-providers', 'organization', orgUuid],
    queryFn: () => listOrganizationLLMProviders(orgUuid ?? ''),
    enabled: Boolean(orgUuid && model && prompt),
    staleTime: 300000,
    retry: false,
  });
  const selected = useMemo(() => resolveSessionModel(providers.data ?? [], model), [providers.data, model]);
  const configured = selected?.context_window != null || selected?.max_output_tokens != null;
  const catalog = useQuery({
    queryKey: ['console', 'llm-model-capabilities', orgUuid],
    queryFn: () => listModelCapabilities(orgUuid ?? ''),
    enabled: Boolean(orgUuid && prompt && selected && !configured),
    staleTime: 300000,
    retry: false,
  });
  const capabilities = useMemo(() => modelCapabilityIndex(catalog.data?.models), [catalog.data]);
  const capacity =
    selected && (configured || catalog.data)
      ? (selected.context_window ?? recommendedCapabilities(capabilities, selected.id, configured).contextWindow)
      : undefined;
  return { model, context: contextReading(prompt, capacity) };
}

export function latestSessionUsage(events: QuickstartSessionEvent[], sessionUsage: unknown) {
  const detail = inspectorSessionUsage(objectRecord(sessionUsage));
  const detailTotal = tokenReading(detail)?.total ?? 0;
  for (let i = events.length - 1; i >= 0; i--) {
    if (events[i].type !== 'session.usage' || !events[i].usage) continue;
    const snapshot = inspectorSessionUsage(objectRecord(events[i].usage));
    const tokens = tokenReading(snapshot);
    if (tokens && tokens.total >= detailTotal) return snapshot;
    break;
  }
  return detailTotal ? detail : undefined;
}

export function tokenReading({ input, output, cacheRead, cacheWrite }: InspectorSessionUsage) {
  const prompt = input + cacheRead + cacheWrite;
  const total = prompt + output;
  if (!total || ![input, output, cacheRead, cacheWrite].every((value) => Number.isSafeInteger(value) && value >= 0))
    return null;
  return { total, hit: prompt ? Math.round((cacheRead / prompt) * 100) : null };
}

export function compactTokens(value: number) {
  if (value < 1000) return String(value);
  const millions = value >= 999950;
  const count = value / (millions ? 1000000 : 1000);
  return `${Number(count.toFixed(1))}${millions ? 'M' : 'K'}`;
}
