import { useQueryClient } from '@tanstack/react-query';
import { useEffect } from 'react';
import { createAgent } from '../api';
import { invalidateAgentsCaches } from '../query-keys';
import type { AgentApiResponse, CreateAgentInput } from '../types';
import { navigateToAgentConfig, navigateToInternalHref } from '../utils';
import { CreateAgentEditor } from './create-dialog';
import { agentCreateHref } from './creation-route';

export function AgentCreatePage({
  workspaceId,
  onClose,
  onCreate,
}: {
  workspaceId: string;
  onClose?: () => void;
  onCreate?: (input: CreateAgentInput) => Promise<AgentApiResponse>;
}) {
  const queryClient = useQueryClient();
  useEffect(() => {
    const url = new URL(window.location.href);
    if (url.searchParams.get('create_agent') === '1') {
      window.history.replaceState(window.history.state, '', agentCreateHref(workspaceId));
      window.dispatchEvent(new window.PopStateEvent('popstate'));
    }
  }, [workspaceId]);
  const handleCreate =
    onCreate ??
    (async (input: CreateAgentInput) => {
      const created = await createAgent(input, workspaceId);
      void invalidateAgentsCaches(queryClient, workspaceId);
      return created;
    });
  return (
    <CreateAgentEditor
      workspaceId={workspaceId}
      onCreate={handleCreate}
      onCreated={(agent) => {
        onClose?.();
        navigateToAgentConfig(workspaceId, agent.id);
      }}
      onClose={() => {
        onClose?.();
        navigateToInternalHref(`/workspaces/${encodeURIComponent(workspaceId || 'default')}/agents`);
      }}
    />
  );
}
