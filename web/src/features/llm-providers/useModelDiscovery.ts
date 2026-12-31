import { useEffect, useRef, useState } from 'react';
import { useI18n } from '../../shared/i18n';
import { toast } from '../../shared/ui/sonner';
import type { APIBackend, LLMModel, LLMProvider } from './api';
import { readableError } from './catalog';

type DiscoveryInput = {
  baseUrl: string;
  apiKey: string;
  apiBackend: APIBackend;
  provider: LLMProvider | null;
};

export type DiscoverModels = (request: DiscoveryInput & { signal: AbortSignal }) => Promise<LLMModel[]>;

type Discovery = { status: 'idle' } | { status: 'loading' } | { status: 'selecting'; models: LLMModel[] };

export function useModelDiscovery(onDiscoverModels: DiscoverModels) {
  const { msg } = useI18n();
  const [state, setState] = useState<Discovery>({ status: 'idle' });
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);

  function cancelDiscovery() {
    request.current?.abort();
    request.current = null;
    setState({ status: 'idle' });
  }

  async function discover(input: DiscoveryInput) {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    const { signal } = controller;
    setState({ status: 'loading' });
    try {
      const models = await onDiscoverModels({ ...input, signal });
      if (signal.aborted) return;
      if (models.length) {
        setState({ status: 'selecting', models });
        return;
      }
      toast.info(msg('llmModels.discoverEmpty', 'The provider returned no models. You can add model IDs later.'), {
        id: 'llm-models-discover',
      });
    } catch (error) {
      if (signal.aborted) return;
      toast.error(readableError(error, msg), { id: 'llm-models-discover' });
    } finally {
      if (!signal.aborted) request.current = null;
    }
    setState({ status: 'idle' });
  }

  return {
    discovering: state.status === 'loading',
    candidates: state.status === 'selecting' ? state.models : null,
    cancelDiscovery,
    discover,
  };
}
