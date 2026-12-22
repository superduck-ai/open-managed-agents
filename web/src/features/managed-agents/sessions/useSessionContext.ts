import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useWorkspace } from '@/shared/workspaces/context';
import { listModelCapabilities, listOrganizationLLMProviders, type LLMModel } from '../../llm-providers/api';
import {
  modelCapabilityIndex,
  recommendedCapabilities,
  type ModelCapabilityIndex,
} from '../../llm-providers/model-capabilities';
import type { QuickstartSessionEvent, SessionApiResponse } from '../types';
import { contextReading, lastPrompt, resolveSessionModel, sessionComposerModel } from './sessionUsage';

function hasCapacityOverride(model: LLMModel) {
  return model.context_window != null || model.max_output_tokens != null;
}

function resolveContextWindow(model: LLMModel | undefined, catalog: ModelCapabilityIndex | undefined) {
  if (!model) return undefined;
  if (model.context_window != null) return model.context_window;
  const configured = hasCapacityOverride(model);
  if (!configured && !catalog) return undefined;
  return recommendedCapabilities(catalog, model.id, configured).contextWindow;
}

export function useSessionContext(
  session: Pick<SessionApiResponse, 'agent'> | null,
  events: QuickstartSessionEvent[] | undefined,
  mainLane: boolean,
) {
  const { orgUuid } = useWorkspace();
  const model = mainLane ? sessionComposerModel(session?.agent, events ?? []) : '';
  const prompt = model && events ? lastPrompt(events, model) : null;
  const providers = useQuery({
    queryKey: ['console', 'llm-providers', 'organization', orgUuid],
    queryFn: () => listOrganizationLLMProviders(orgUuid ?? ''),
    enabled: Boolean(orgUuid && prompt),
    staleTime: 300000,
    retry: false,
  });
  const available = providers.isSuccess ? providers.data : undefined;
  const selected = useMemo(() => resolveSessionModel(available ?? [], model), [available, model]);
  const catalog = useQuery({
    queryKey: ['console', 'llm-model-capabilities', orgUuid],
    queryFn: () => listModelCapabilities(orgUuid ?? ''),
    enabled: Boolean(orgUuid && prompt && selected && !hasCapacityOverride(selected)),
    staleTime: 300000,
    retry: false,
  });
  const models = catalog.isSuccess ? catalog.data.models : undefined;
  const capabilities = useMemo(() => models && modelCapabilityIndex(models), [models]);
  const capacity = resolveContextWindow(selected, capabilities);
  return { model, context: contextReading(prompt, capacity, session?.agent) };
}
