import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { Locale } from '../../../shared/i18n';
import type { AgentModelOption } from '../agents/create-dialog-model';
import { createAgent } from '../api';
import type { AgentApiResponse, EnvironmentApiResponse } from '../types';
import { errorMessage } from '../utils';
import { quickstartCopy } from './copy';
import {
  findQuickstartEnvironment,
  findQuickstartEnvironmentByName,
  findQuickstartSession,
  loadQuickstartEnvironmentsPage,
  loadQuickstartResources,
  retrieveQuickstartEnvironment,
  saveQuickstartEnvironment,
  saveQuickstartSession,
} from './api';
import {
  quickstartAgentBody,
  quickstartBinding,
  quickstartDraft,
  quickstartSavedDraft,
  type QuickstartDraft,
  type QuickstartScenarioID,
} from './model';
import {
  chooseQuickstartScenario,
  initialQuickstartProgress,
  loadQuickstartProgress,
  storeQuickstartProgress,
  type QuickstartProgress,
} from './progress';

function mergeUniqueEnvironments(
  initial: EnvironmentApiResponse[],
  pages: Array<{ environments: EnvironmentApiResponse[] }> | undefined,
  recovered: EnvironmentApiResponse | null | undefined,
) {
  const merged = new Map<string, EnvironmentApiResponse>();
  if (recovered) merged.set(recovered.id, recovered);
  for (const item of initial) merged.set(item.id, item);
  for (const page of pages ?? []) {
    for (const item of page.environments) merged.set(item.id, item);
  }
  return [...merged.values()];
}

function useWizardEnvironments(
  accountID: string,
  workspaceID: string,
  environmentID: string,
  initialEnvironments: EnvironmentApiResponse[] | undefined,
  initialNextPage: string | null | undefined,
) {
  const moreEnvironments = useInfiniteQuery({
    queryKey: ['quickstart-environments-more', accountID, workspaceID, initialNextPage],
    enabled: false,
    retry: false,
    gcTime: 0,
    initialPageParam: initialNextPage,
    queryFn: ({ pageParam, signal }) => loadQuickstartEnvironmentsPage(workspaceID, pageParam, signal),
    getNextPageParam: ({ nextPage }, _pages, _cursor, cursors) =>
      nextPage && !cursors.includes(nextPage) ? nextPage : undefined,
  });
  const loadedEnvironments = useMemo(
    () => mergeUniqueEnvironments(initialEnvironments ?? [], moreEnvironments.data?.pages, null),
    [initialEnvironments, moreEnvironments.data?.pages],
  );
  const missingSavedEnvironmentID =
    initialEnvironments &&
    environmentID &&
    environmentID !== 'new' &&
    !loadedEnvironments.some((item) => item.id === environmentID)
      ? environmentID
      : '';
  const savedEnvironment = useQuery({
    queryKey: ['quickstart-saved-environment', accountID, workspaceID, missingSavedEnvironmentID],
    enabled: Boolean(missingSavedEnvironmentID),
    queryFn: ({ signal }) => retrieveQuickstartEnvironment(missingSavedEnvironmentID, workspaceID, signal),
    retry: false,
  });
  const environments = useMemo(
    () => mergeUniqueEnvironments(loadedEnvironments, undefined, savedEnvironment.data),
    [loadedEnvironments, savedEnvironment.data],
  );
  const activeEnvironments = useMemo(() => environments.filter((item) => !item.archived_at), [environments]);
  return {
    environments,
    activeEnvironments,
    missingSavedEnvironmentID,
    savedEnvironment,
    hasMoreEnvironments: moreEnvironments.data ? moreEnvironments.hasNextPage : Boolean(initialNextPage),
    loadingMoreEnvironments: moreEnvironments.isFetching,
    moreEnvironmentsError: moreEnvironments.error ? errorMessage(moreEnvironments.error) : null,
    loadMoreEnvironments: () => void moreEnvironments.fetchNextPage({ cancelRefetch: false }),
  };
}

function preferredDefaultEnvironment(activeEnvironments: EnvironmentApiResponse[], hasMoreInitial: boolean) {
  return (
    activeEnvironments.find((item) => item.name === 'Default') ??
    (!hasMoreInitial && activeEnvironments.length === 1 ? activeEnvironments[0] : undefined)
  );
}

function deriveWizardState(
  progress: QuickstartProgress,
  agents: AgentApiResponse[],
  environments: EnvironmentApiResponse[],
  activeEnvironments: EnvironmentApiResponse[],
  models: AgentModelOption[],
  busy: boolean,
  checkedNamedEnvironment: EnvironmentApiResponse | null,
) {
  const agent = agents.find((item) => item.id === progress.agentID) ?? null;
  const environment = activeEnvironments.find((item) => item.id === progress.environmentID) ?? null;
  const draft = agent ? quickstartSavedDraft(agent) : progress.drafts[progress.scenarioID];
  const candidates = agents.filter((item) => item.name.trim() === draft.name.trim());
  const trimmedEnvironmentName = progress.environmentName.trim();
  const namedEnvironment =
    progress.environmentID === 'new' && trimmedEnvironmentName
      ? (environments.find((item) => item.name.trim() === trimmedEnvironmentName) ??
        (checkedNamedEnvironment?.name.trim() === trimmedEnvironmentName ? checkedNamedEnvironment : undefined))
      : undefined;
  const modelAvailable = models.some((model) => model.id === draft.modelID);
  const agentValid = Boolean((agent || (draft.name.trim() && draft.system.trim())) && modelAvailable);
  const reachableStep = agent && modelAvailable ? (environment ? 3 : 2) : 1;
  const navigationDisabled = busy || Boolean(progress.pending);
  return {
    agent,
    environment,
    draft,
    candidates,
    namedEnvironment,
    modelAvailable,
    agentValid,
    reachableStep,
    navigationDisabled,
  };
}

export function useQuickstartWizard(
  workspaceID: string,
  accountID: string,
  locale: Locale,
  models: AgentModelOption[],
) {
  const modelID = models[0]?.id ?? '';
  const storageKey = `oma-quickstart-v1:${accountID}:${workspaceID}`;
  const text = quickstartCopy(locale);
  const client = useQueryClient();
  const resourceKey = ['quickstart-resources', accountID, workspaceID];
  const resources = useQuery({
    queryKey: resourceKey,
    queryFn: ({ signal }) => loadQuickstartResources(workspaceID, signal),
    retry: false,
  });
  const [progress, setProgress] = useState(() => {
    client.setQueryDefaults([storageKey], { gcTime: Infinity });
    return (
      client.getQueryData<QuickstartProgress>([storageKey]) ??
      loadQuickstartProgress(storageKey) ??
      initialQuickstartProgress(quickstartDraft('hello', locale, modelID))
    );
  });
  const current = useRef(progress);
  const lock = useRef(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [checkedNamedEnvironment, setCheckedNamedEnvironment] = useState<EnvironmentApiResponse | null>(null);
  const [unmatchedOperationID, setUnmatchedOperationID] = useState('');
  const [storageAvailable, setStorageAvailable] = useState(true);
  const mounted = useRef(true);
  const actionController = useRef<AbortController | null>(null);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      actionController.current?.abort();
      actionController.current = null;
    };
  }, []);
  const update = useCallback(
    (change: (value: QuickstartProgress) => QuickstartProgress) => {
      if (!mounted.current) return;
      const next = change(current.current);
      current.current = next;
      setStorageAvailable(storeQuickstartProgress(storageKey, next));
      client.setQueryData([storageKey], next);
      setProgress(next);
    },
    [storageKey, client],
  );
  const agents = resources.data?.agents ?? [];
  const environmentState = useWizardEnvironments(
    accountID,
    workspaceID,
    progress.environmentID,
    resources.data?.environments,
    resources.data?.environmentsNextPage,
  );
  const {
    environments,
    activeEnvironments,
    missingSavedEnvironmentID,
    savedEnvironment,
    hasMoreEnvironments,
    loadingMoreEnvironments,
    moreEnvironmentsError,
    loadMoreEnvironments,
  } = environmentState;
  const {
    agent,
    environment,
    draft,
    candidates,
    namedEnvironment,
    modelAvailable,
    agentValid,
    reachableStep,
    navigationDisabled,
  } = deriveWizardState(progress, agents, environments, activeEnvironments, models, busy, checkedNamedEnvironment);
  const canNavigate = (step: number) =>
    !navigationDisabled && step >= 0 && step <= 3 && (step <= progress.step || step <= reachableStep);
  const navigate = (step: number) => {
    if (canNavigate(step)) update((value) => ({ ...value, step }));
  };

  useEffect(() => {
    if (!resources.data) return;
    if (!current.current.environmentID) {
      const preferred = preferredDefaultEnvironment(activeEnvironments, Boolean(resources.data.environmentsNextPage));
      if (preferred) update((value) => ({ ...value, environmentID: preferred.id }));
    }
    if (
      current.current.agentID &&
      current.current.agentID !== 'new' &&
      !resources.data.agents.some((item) => item.id === current.current.agentID)
    ) {
      update((value) => ({ ...value, agentID: '', sessionID: '', step: Math.min(value.step, 1) }));
      setError(text.restoreFailed);
    }
    const pendingSavedLookup =
      missingSavedEnvironmentID === current.current.environmentID &&
      (savedEnvironment.isPending || savedEnvironment.isError);
    if (
      !pendingSavedLookup &&
      current.current.environmentID !== 'new' &&
      current.current.environmentID &&
      !activeEnvironments.some((item) => item.id === current.current.environmentID)
    ) {
      update((value) => ({ ...value, environmentID: '', sessionID: '', step: Math.min(value.step, 2) }));
      setError(text.restoreFailed);
    }
  }, [
    activeEnvironments,
    missingSavedEnvironmentID,
    resources.data,
    savedEnvironment.isError,
    savedEnvironment.isPending,
    text.restoreFailed,
    update,
  ]);

  const defaultAgent = progress.step === 1 && !progress.agentID ? candidates[0] : undefined;
  useEffect(() => {
    if (defaultAgent && !busy && !progress.pending) update((value) => ({ ...value, agentID: defaultAgent.id }));
  }, [defaultAgent, busy, progress.pending, update]);

  const addResource = (item: AgentApiResponse | EnvironmentApiResponse) => {
    client.setQueryData<Awaited<ReturnType<typeof loadQuickstartResources>>>(resourceKey, (value) => {
      if (!value) return value;
      return item.type === 'agent'
        ? { ...value, agents: [...value.agents.filter((agent) => agent.id !== item.id), item] }
        : { ...value, environments: [...value.environments.filter((environment) => environment.id !== item.id), item] };
    });
  };
  const begin = () => {
    if (lock.current) return false;
    lock.current = true;
    setBusy(true);
    setError(null);
    return true;
  };
  const end = () => {
    lock.current = false;
    if (mounted.current) setBusy(false);
  };
  const failed = (cause: unknown) => {
    const status = typeof cause === 'object' && cause && 'status' in cause ? Number(cause.status) : 0;
    if (status >= 400 && status < 500) update((value) => ({ ...value, pending: null }));
    if (mounted.current) setError(errorMessage(cause));
  };
  const saveAgent = async () => {
    if (current.current.pending || !agentValid || !begin()) return;
    try {
      if (agent) {
        update((value) => ({ ...value, step: 2 }));
        return;
      }
      const id = crypto.randomUUID();
      update((value) => ({ ...value, pending: { kind: 'agent', id } }));
      const saved = await createAgent(
        { ...quickstartAgentBody(draft), metadata: { quickstart_operation_id: id } },
        workspaceID,
      );
      addResource(saved);
      update((value) => ({ ...value, agentID: saved.id, step: 2, pending: null }));
    } catch (cause) {
      failed(cause);
    } finally {
      end();
    }
  };
  const startActionController = () => {
    actionController.current?.abort();
    const controller = new AbortController();
    actionController.current = controller;
    return controller;
  };
  const releaseActionController = (controller: AbortController) => {
    if (actionController.current === controller) actionController.current = null;
  };
  const isActionAborted = (controller: AbortController, cause?: unknown) =>
    controller.signal.aborted || !mounted.current || (cause as Error)?.name === 'AbortError';
  const saveEnvironment = async () => {
    if (
      current.current.pending ||
      (!environment && (progress.environmentID !== 'new' || !progress.environmentName.trim())) ||
      namedEnvironment?.archived_at ||
      !begin()
    )
      return;
    const controller = startActionController();
    try {
      const existing =
        environment ??
        namedEnvironment ??
        (await findQuickstartEnvironmentByName(progress.environmentName, workspaceID, controller.signal));
      if (isActionAborted(controller)) return;
      if (existing?.archived_at) {
        setCheckedNamedEnvironment(existing);
        return;
      }
      if (existing) {
        addResource(existing);
        update((value) => ({ ...value, environmentID: existing.id, step: 3 }));
        return;
      }
      const id = crypto.randomUUID();
      update((value) => ({ ...value, pending: { kind: 'environment', id } }));
      const saved = await saveQuickstartEnvironment(progress.environmentName, id, workspaceID);
      if (!mounted.current) return;
      addResource(saved);
      update((value) => ({ ...value, environmentID: saved.id, step: 3, pending: null }));
    } catch (cause) {
      if (!isActionAborted(controller, cause)) failed(cause);
    } finally {
      releaseActionController(controller);
      end();
    }
  };
  const recover = async () => {
    const pending = current.current.pending;
    if (!pending || !begin()) return;
    setUnmatchedOperationID('');
    const controller = startActionController();
    try {
      const loaded = await loadQuickstartResources(workspaceID, controller.signal);
      if (isActionAborted(controller)) return;
      client.setQueryData(resourceKey, loaded);
      const results =
        pending.kind === 'session'
          ? await findQuickstartSession(pending.id, workspaceID, current.current.agentID, controller.signal)
          : pending.kind === 'environment'
            ? await findQuickstartEnvironment(
                pending.id,
                workspaceID,
                {
                  environments: loaded.environments,
                  nextPage: loaded.environmentsNextPage,
                },
                controller.signal,
              )
            : loaded.agents.filter((item) => item.metadata?.quickstart_operation_id === pending.id);
      if (isActionAborted(controller)) return;
      if (results.length !== 1) {
        if (!results.length) setUnmatchedOperationID(pending.id);
        setError(results.length ? text.duplicate : text.notFound);
        return;
      }
      const saved = results[0];
      if (pending.kind === 'environment') addResource(saved as EnvironmentApiResponse);
      update((value) => ({
        ...value,
        pending: null,
        ...(pending.kind === 'agent'
          ? { agentID: saved.id, step: 2 }
          : pending.kind === 'environment'
            ? { environmentID: saved.id, step: 3 }
            : { sessionID: saved.id }),
      }));
    } catch (cause) {
      if (!isActionAborted(controller, cause)) setError(errorMessage(cause));
    } finally {
      releaseActionController(controller);
      end();
    }
  };
  const canAbandonPending = () =>
    Boolean(current.current.pending && current.current.pending.id === unmatchedOperationID && !lock.current);
  const abandonPending = () => {
    if (!canAbandonPending()) return;
    update((value) => ({ ...value, pending: null }));
    setUnmatchedOperationID('');
    setError(null);
  };
  const createSession = async () => {
    if (!agent || !environment || current.current.pending || !begin()) return null;
    const binding = quickstartBinding(agent, environment.id);
    const id = crypto.randomUUID();
    update((value) => ({
      ...value,
      pending: { kind: 'session', id },
      sessionBinding: binding,
      sessionID: '',
      unconfirmedMessage: '',
    }));
    try {
      const session = await saveQuickstartSession(agent, environment.id, id, workspaceID);
      if (!mounted.current) return null;
      client.setQueryData(['quickstart-session', accountID, workspaceID, session.id], session);
      update((value) => ({ ...value, sessionID: session.id, pending: null }));
      return session;
    } catch (cause) {
      failed(cause);
      return null;
    } finally {
      end();
    }
  };
  const chooseScenario = (scenarioID: QuickstartScenarioID) =>
    update((value) => chooseQuickstartScenario(value, scenarioID, quickstartDraft(scenarioID, locale, modelID)));
  const editDraft = (change: Partial<QuickstartDraft>) =>
    update((value) => ({
      ...value,
      drafts: { ...value.drafts, [value.scenarioID]: { ...value.drafts[value.scenarioID], ...change } },
    }));
  return {
    progress,
    modelAvailable,
    agentValid,
    reachableStep,
    navigationDisabled,
    canNavigate,
    navigate,
    update,
    resources,
    restoringResources:
      resources.isPending ||
      (Boolean(missingSavedEnvironmentID) && (savedEnvironment.isPending || savedEnvironment.isFetching)),
    resourceRetryNeeded: resources.isError || savedEnvironment.isError,
    retryResources: () => {
      if (resources.isError) void resources.refetch();
      if (savedEnvironment.isError) void savedEnvironment.refetch();
    },
    agent,
    environment,
    draft,
    candidates,
    activeEnvironments,
    hasMoreEnvironments,
    loadingMoreEnvironments,
    moreEnvironmentsError,
    loadMoreEnvironments,
    namedEnvironment,
    busy,
    error: error ?? (savedEnvironment.error ? errorMessage(savedEnvironment.error) : null),
    storageAvailable,
    saveAgent,
    saveEnvironment,
    createSession,
    recover,
    canAbandonPending: canAbandonPending(),
    abandonPending,
    chooseScenario,
    editDraft,
  };
}

export type QuickstartWizard = ReturnType<typeof useQuickstartWizard>;
