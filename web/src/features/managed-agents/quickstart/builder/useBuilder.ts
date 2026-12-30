import { optimizeBuilderPrompt } from './optimizePrompt';
import { requiredEnvironmentPackages } from './environmentRequirements';
import {
  quickstartChatReplyToolResult,
  quickstartTurnMessages,
  type QuickstartToolExecutionResult,
} from '../chatModel';
import { useEffect, useRef, useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useI18n } from '../../../../shared/i18n';
import { blankAgentTemplate, createDialogAgentConfig } from '../../agentConfig';
import type { CreateAgentInput } from '../../types';
import { errorMessage } from '../../utils';
import {
  BuilderOperationNotFoundError,
  BuilderCredentialReadError,
  authenticationServers,
  loadBuilderVaults,
  builderBackend,
  loadBuilderCatalog,
  recoverBuilderOperation,
  selectBuilderEnvironment,
  missingBuilderCredentials,
  type BuilderCatalog,
} from './api';
import { loadQuickstartEnvironmentsPage, quickstartEnvironmentPageLimit } from '../api';
import {
  builderStorageKey,
  loadBuilderState,
  newBuilderState,
  saveBuilderState,
  toolResult,
  builderNextStep,
  invalidateBuilderTest,
  builderTestBinding,
  type BuilderState,
  type BuilderTool,
} from './model';
import { prepareBuilderTool, type BuilderVaultOption } from './dispatch';
import { streamBuilderTurn } from './protocol';
import {
  BuilderVersionConflictError,
  operationKind,
  prepareBuilderMutation,
  reloadBuilderAgent,
  savedBuilderOperationResult,
} from './mutations';

type BuilderInput = { accountId: string; workspaceId: string; orgUuid: string; models: string[] };

function createAbortError() {
  const error = new Error('Aborted');
  error.name = 'AbortError';
  return error;
}

function awaitWithAbort<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  if (signal.aborted) return Promise.reject(createAbortError());
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => reject(createAbortError());
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener('abort', onAbort);
        resolve(value);
      },
      (cause) => {
        signal.removeEventListener('abort', onAbort);
        reject(cause);
      },
    );
  });
}

function mergeCatalogEnvironments(
  existing: BuilderCatalog,
  page: Awaited<ReturnType<typeof loadQuickstartEnvironmentsPage>>,
): BuilderCatalog {
  const seen = new Set(existing.environments.map((item) => item.id));
  return {
    ...existing,
    environments: [...existing.environments, ...page.environments.filter((item) => !seen.has(item.id))],
    environmentsNextPage: page.nextPage,
    environmentsHasMore: page.hasMore,
  };
}

export function useBuilder(input: BuilderInput) {
  const { locale } = useI18n();
  const queryClient = useQueryClient();
  const key = builderStorageKey(input.accountId, input.workspaceId);
  const catalogQueryKey = ['builder-catalog', input.accountId, input.workspaceId] as const;
  const [state, setState] = useState(
    () =>
      loadBuilderState(key) ??
      newBuilderState(createDialogAgentConfig(blankAgentTemplate, locale, undefined, input.models[0])),
  );
  const current = useRef(state);
  const mounted = useRef(true);
  const lock = useRef(false);
  const controller = useRef<AbortController | null>(null);
  const loadMoreController = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [draftEditing, setDraftEditing] = useState(false);
  const [error, setError] = useState('');
  const [partial, setPartial] = useState('');
  const [unmatchedOperationId, setUnmatchedOperationId] = useState('');
  const [vaults, setVaults] = useState<BuilderVaultOption[]>([]);
  const [vaultRevision, setVaultRevision] = useState(0);
  const [vaultsLoading, setVaultsLoading] = useState(false);
  const [vaultsError, setVaultsError] = useState('');
  const [vaultsResolvedKey, setVaultsResolvedKey] = useState('');
  const [loadingMoreEnvironments, setLoadingMoreEnvironments] = useState(false);
  const testEvents = useRef('');
  const catalog = useQuery({
    queryKey: catalogQueryKey,
    queryFn: ({ signal }) => loadBuilderCatalog(input.orgUuid, input.workspaceId, signal),
    retry: false,
  });
  function isActionActive(action: AbortController | null) {
    return Boolean(mounted.current && action && !action.signal.aborted && controller.current === action);
  }
  async function ensureCatalog(signal?: AbortSignal): Promise<BuilderCatalog> {
    if (signal?.aborted) throw createAbortError();
    if (catalog.data) return catalog.data;
    return awaitWithAbort(
      queryClient.ensureQueryData({
        queryKey: catalogQueryKey,
        queryFn: ({ signal: querySignal }) => loadBuilderCatalog(input.orgUuid, input.workspaceId, querySignal),
      }),
      signal,
    );
  }
  async function loadMoreEnvironments() {
    const nextPage = catalog.data?.environmentsNextPage;
    if (!nextPage || loadingMoreEnvironments) return;
    loadMoreController.current?.abort();
    const requestController = new AbortController();
    loadMoreController.current = requestController;
    setLoadingMoreEnvironments(true);
    setError('');
    try {
      const page = await loadQuickstartEnvironmentsPage(input.workspaceId, {
        page: nextPage,
        limit: quickstartEnvironmentPageLimit,
        includeArchived: false,
        signal: requestController.signal,
      });
      if (!mounted.current || requestController.signal.aborted || loadMoreController.current !== requestController)
        return;
      queryClient.setQueryData<BuilderCatalog>(catalogQueryKey, (existing) =>
        existing ? mergeCatalogEnvironments(existing, page) : existing,
      );
    } catch (cause) {
      if (mounted.current && !requestController.signal.aborted && (cause as Error).name !== 'AbortError') {
        setError(errorMessage(cause));
      }
    } finally {
      if (loadMoreController.current === requestController) {
        loadMoreController.current = null;
        if (mounted.current) setLoadingMoreEnvironments(false);
      }
    }
  }
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      controller.current?.abort();
      loadMoreController.current?.abort();
      loadMoreController.current = null;
    };
  }, []);
  useEffect(() => {
    return () => {
      loadMoreController.current?.abort();
      loadMoreController.current = null;
      setLoadingMoreEnvironments(false);
    };
  }, [input.workspaceId]);
  const activeVaultGateKey = ['pick_vault', 'select_vault'].includes(state.gate?.name ?? '')
    ? `${input.workspaceId}:${state.gate?.id ?? ''}:${vaultRevision}`
    : '';
  useEffect(() => {
    if (!catalog.data || !activeVaultGateKey) return;
    let active = true;
    const vaultController = new AbortController();
    setVaultsLoading(true);
    setVaultsError('');
    const servers = authenticationServers(state.savedConfig ?? state.config, catalog.data);
    void loadBuilderVaults(input.workspaceId, servers, vaultController.signal)
      .then((options) => {
        if (active) {
          setVaults(options);
          setVaultsResolvedKey(activeVaultGateKey);
          setVaultsLoading(false);
        }
      })
      .catch((cause) => {
        if (active && !vaultController.signal.aborted && (cause as Error)?.name !== 'AbortError') {
          setVaultsError(errorMessage(cause));
          setVaultsLoading(false);
        }
      });
    return () => {
      active = false;
      vaultController.abort();
    };
  }, [activeVaultGateKey, catalog.data, input.workspaceId]);
  function update(change: (value: BuilderState) => BuilderState) {
    if (!mounted.current) return;
    const next = change(current.current);
    if (!saveBuilderState(key, next))
      throw new Error('Unable to save this builder history. Free browser storage before continuing.');
    current.current = next;
    setState(next);
  }
  async function run(action: () => Promise<void>) {
    if (lock.current) return;
    lock.current = true;
    controller.current = new AbortController();
    setBusy(true);
    setError('');
    try {
      await action();
    } catch (cause) {
      if (mounted.current && (cause as Error).name !== 'AbortError') setError(errorMessage(cause));
    } finally {
      lock.current = false;
      if (mounted.current) {
        setBusy(false);
        setPartial('');
      }
    }
  }
  async function executeQuickstartTool(call: BuilderTool): Promise<QuickstartToolExecutionResult | null> {
    const action = controller.current;
    const loadedCatalog = await ensureCatalog(action?.signal);
    if (!isActionActive(action)) return null;
    try {
      const prepared = await awaitWithAbort(
        prepareBuilderTool({
          state: current.current,
          tool: call,
          catalog: loadedCatalog,
          models: input.models,
          workspaceId: input.workspaceId,
          signal: action?.signal,
        }),
        action?.signal,
      );
      if (!isActionActive(action)) return null;
      if (prepared.vaults) setVaults(prepared.vaults);
      update((value) => ({ ...value, ...prepared.patch, ...(prepared.gate ? { gate: call } : {}) }));
      if (prepared.gate) return null;
      return {
        content: typeof prepared.result === 'string' ? prepared.result : JSON.stringify(prepared.result ?? null),
      };
    } catch (cause) {
      if ((cause as Error).name === 'AbortError' || !isActionActive(action)) return null;
      if (cause instanceof BuilderCredentialReadError) {
        update((value) => ({ ...value, gate: call, readError: errorMessage(cause) }));
        return null;
      }
      return { content: errorMessage(cause), isError: true };
    }
  }
  async function runToolQueue(toolCalls: BuilderTool[]) {
    const action = controller.current;
    for (const call of toolCalls) {
      if (!isActionActive(action)) return false;
      const result = await executeQuickstartTool(call);
      if (!result || !isActionActive(action)) return false;
      update((value) => toolResult(value, call, result.content, result.isError));
    }
    return true;
  }
  async function startQuickstartTurn(round = 0): Promise<void> {
    const action = controller.current;
    if (!isActionActive(action)) return;
    const loadedCatalog = await ensureCatalog(action?.signal);
    if (!isActionActive(action) || current.current.operation || current.current.gate) return;
    if (round >= 16) throw new Error('The builder paused after several steps. Continue to resume.');
    let toolCalls = current.current.queue;
    if (!toolCalls.length) {
      const value = current.current;
      const [{ builderSystem }, { builderTools }] = await awaitWithAbort(
        Promise.all([import('./prompt'), import('./toolDefinitions')]),
        action?.signal,
      );
      if (!isActionActive(action) || current.current.operation || current.current.gate) return;
      const baseMessages = quickstartTurnMessages(value.messages, {
        step: value.step,
        wantsSchedule: value.wantsSchedule,
        config: value.config,
        modelID: input.models[0],
        locale,
      });
      const turn = await streamBuilderTurn({
        ...input,
        model: input.models[0],
        backend: builderBackend(input.models[0], loadedCatalog),
        system: builderSystem(
          value,
          locale,
          input.models,
          loadedCatalog.skills,
          value.sessionID && !value.testClosed ? testEvents.current : '',
          loadedCatalog.agents,
          loadedCatalog.capabilities,
        ),
        tools: builderTools(input.models),
        messages: baseMessages,
        signal: action!.signal,
        onText: (text) => {
          if (isActionActive(action)) setPartial(text);
        },
      });
      if (!isActionActive(action)) return;
      update((prev) => ({ ...prev, messages: [...prev.messages, turn.message], queue: turn.tools }));
      setPartial('');
      toolCalls = turn.tools;
    }
    if (toolCalls.length && (await runToolQueue(toolCalls)) && isActionActive(action)) {
      await startQuickstartTurn(round + 1);
    }
  }
  function sendChatReply(text: string) {
    const trimmedReply = text.trim();
    if (!trimmedReply) return Promise.resolve();
    return run(async () => {
      if (current.current.operation) throw new Error('Check the pending save before continuing.');
      update((value) => {
        const call = value.gate;
        if (!call && value.queue.length) throw new Error('Continue the pending tools before sending a message.');
        const next = call ? toolResult(value, call, quickstartChatReplyToolResult(call, trimmedReply, locale)) : value;
        return { ...next, initialized: true, messages: [...next.messages, { role: 'user', content: trimmedReply }] };
      });
      await startQuickstartTurn();
    });
  }
  async function completeAwaitingTool(call: BuilderTool, result: unknown, patch: Partial<BuilderState> = {}) {
    update((value) => toolResult({ ...value, ...patch }, call, result));
    await startQuickstartTurn();
  }
  function resolve(result: unknown, patch: Partial<BuilderState> = {}) {
    return run(async () => {
      const call = current.current.gate;
      if (!call || current.current.operation) return;
      await completeAwaitingTool(call, result, patch);
    });
  }
  function isCurrentWrite(action: AbortController | null, tool: BuilderTool) {
    return Boolean(
      mounted.current &&
      action &&
      !action.signal.aborted &&
      controller.current === action &&
      current.current.gate?.id === tool.id,
    );
  }
  async function write(tool: BuilderTool) {
    const operation = { id: crypto.randomUUID(), kind: operationKind(tool), toolId: tool.id };
    const action = controller.current;
    try {
      const sendMutation = await prepareBuilderMutation(
        current.current,
        tool,
        operation.id,
        input.workspaceId,
        input.orgUuid,
      );
      if (!isCurrentWrite(action, tool)) return;
      update((value) => ({ ...value, operation }));
      const patch = await sendMutation();
      if (patch.config && catalog.data && !authenticationServers(patch.config, catalog.data).length) {
        patch.vaults = [];
        patch.skippedServers = [];
      }
      if (!mounted.current) return;
      update((value) =>
        toolResult({ ...value, ...patch, operation: null }, tool, {
          saved: true,
          ...savedBuilderOperationResult(operation.kind, { ...value, ...patch }),
        }),
      );
    } catch (cause) {
      if (!mounted.current) return;
      const status = typeof cause === 'object' && cause && 'status' in cause ? Number(cause.status) : 0;
      if ((cause instanceof BuilderVersionConflictError || status === 409) && tool.name === 'build_agent_config') {
        update((value) => ({ ...value, operation: null }));
        const patch = await reloadBuilderAgent(current.current, input.workspaceId);
        update((value) =>
          toolResult(
            { ...value, ...patch, operation: null },
            tool,
            { error: 'Agent changed elsewhere. Re-propose the requested changes on the latest saved configuration.' },
            true,
          ),
        );
      } else if (status >= 400 && status < 500) update((value) => ({ ...value, operation: null }));
      throw cause;
    }
  }
  const editDraft = async (config: CreateAgentInput) => {
    let applied = false;
    await run(async () => {
      const value = current.current;
      if (value.agent || value.operation || value.gate?.name !== 'build_agent_config' || !catalog.data) return;
      const tool = { ...value.gate, input: config };
      const prepared = await prepareBuilderTool({
        state: value,
        tool,
        catalog: catalog.data,
        models: input.models,
        workspaceId: input.workspaceId,
      });
      update((state) => ({
        ...state,
        ...prepared.patch,
        gate: tool,
        queue: state.queue.map((item) => (item.id === tool.id ? tool : item)),
        messages: state.messages.map((message) => ({
          ...message,
          content:
            typeof message.content === 'string'
              ? message.content
              : message.content.map((block) =>
                  block.type === 'tool_use' && block.id === tool.id ? { ...block, input: config } : block,
                ),
        })),
      }));
      applied = true;
      setDraftEditing(false);
    });
    return applied;
  };
  const confirm = () =>
    run(async () => {
      const action = controller.current;
      const tool = current.current.gate;
      if (!tool || current.current.operation || draftEditing) return;
      const loadedCatalog = await ensureCatalog(action?.signal);
      if (!isActionActive(action)) return;
      const prepared = await awaitWithAbort(
        prepareBuilderTool({
          state: current.current,
          tool,
          catalog: loadedCatalog,
          models: input.models,
          workspaceId: input.workspaceId,
          signal: action?.signal,
        }),
        action?.signal,
      );
      if (!isActionActive(action)) return;
      if (!prepared.gate) {
        update((value) => toolResult({ ...value, ...prepared.patch }, tool, prepared.result));
        await startQuickstartTurn();
        return;
      }
      if (prepared.patch) update((value) => ({ ...value, ...prepared.patch }));
      await write(tool);
      await catalog.refetch();
      await startQuickstartTurn();
    });
  const startTemplate = (config: CreateAgentInput) =>
    run(async () => {
      if (current.current.initialized) return;
      const initial = newBuilderState(config);
      const tool: BuilderTool = { id: crypto.randomUUID(), name: 'build_agent_config', input: initial.config };
      update(() => ({
        ...initial,
        initialized: true,
        messages: [
          {
            role: 'user',
            content: initial.config.description || initial.config.system || initial.config.name,
          },
          { role: 'assistant', content: [{ type: 'tool_use', ...tool }] },
        ],
        queue: [tool],
        gate: tool,
      }));
      await write(tool);
      await catalog.refetch();
      await startQuickstartTurn();
    });
  const recover = () =>
    run(async () => {
      const tool = current.current.queue.find((item) => item.id === current.current.operation?.toolId);
      setUnmatchedOperationId('');
      const recovered = await recoverBuilderOperation(current.current, input.workspaceId).catch((cause) => {
        if (mounted.current && cause instanceof BuilderOperationNotFoundError)
          setUnmatchedOperationId(current.current.operation?.id ?? '');
        throw cause;
      });
      if (!mounted.current) return;
      const restored = {
        ...recovered,
        sessionBinding: recovered.sessionID ? builderTestBinding(recovered) : recovered.sessionBinding,
      };
      update(() =>
        tool
          ? toolResult(restored, tool, {
              recovered: true,
              ...savedBuilderOperationResult(operationKind(tool), restored),
            })
          : restored,
      );
      await catalog.refetch();
      await startQuickstartTurn();
    });
  const selectEnvironment = (id: string) =>
    run(async () => {
      const action = controller.current;
      const tool = current.current.gate;
      if (!tool || !isActionActive(action)) return;
      const environment = await awaitWithAbort(
        selectBuilderEnvironment(
          id,
          input.workspaceId,
          requiredEnvironmentPackages(current.current.savedConfig ?? current.current.config),
          action?.signal,
        ),
        action?.signal,
      );
      if (!isActionActive(action) || current.current.gate?.id !== tool.id) return;
      await completeAwaitingTool(
        tool,
        { ...environment, runtime_verified: false, selected: true },
        { ...invalidateBuilderTest(current.current), environment },
      );
    });
  const credentialDone = () =>
    run(async () => {
      if (!catalog.data) return;
      const tool = current.current.gate;
      if (!tool) return;
      const server = authenticationServers(current.current.savedConfig ?? current.current.config, catalog.data).find(
        (item) => item.name === tool.input.mcp_server_name,
      );
      if (!server) throw new Error('This service is no longer configured.');
      const missing = await missingBuilderCredentials(
        { ...current.current, skippedServers: current.current.skippedServers.filter((url) => url !== server.url) },
        catalog.data,
        input.workspaceId,
      );
      if (!server || missing.some((item) => item.url === server.url))
        throw new Error(
          'The required credential is still missing. Connect the configured service or explicitly skip it.',
        );
      await completeAwaitingTool(
        tool,
        { authorized: true, service: tool.input.mcp_server_name },
        { skippedServers: current.current.skippedServers.filter((url) => url !== server.url) },
      );
    });
  const closeTest = (summary: string) =>
    run(async () => {
      const gate = current.current.gate;
      update((value) => ({ ...value, testClosed: true, testSummary: summary }));
      if (gate?.name === 'await_test_run')
        update((value) => toolResult(value, gate, { session_id: value.sessionID, events: JSON.parse(summary) }));
      else
        update((value) => {
          let next = value;
          for (const tool of value.queue) next = toolResult(next, tool, 'The user ended the test.');
          return {
            ...next,
            messages: [
              ...next.messages,
              {
                role: 'user',
                content: locale === 'zh-CN' ? '结束试跑并复盘。' : 'End the test and review the results.',
              },
            ],
          };
        });
      await startQuickstartTurn();
    });
  const completeOfferNextStep = () =>
    run(async () => {
      const call = current.current.gate;
      if (!call || call.name !== 'offer_next_step' || current.current.operation) return;
      await completeAwaitingTool(
        call,
        { user_choice: locale === 'zh-CN' ? '继续' : 'Continue' },
        {
          step: builderNextStep(current.current),
        },
      );
    });
  return {
    state,
    catalog,
    busy,
    error,
    partial,
    vaults,
    vaultsLoading,
    vaultsError,
    vaultsReady: Boolean(
      activeVaultGateKey && catalog.data && vaultsResolvedKey === activeVaultGateKey && !vaultsLoading && !vaultsError,
    ),
    loadingMoreEnvironments,
    loadMoreEnvironments,
    retryVaults: () => setVaultRevision((value) => value + 1),
    retryRead: () =>
      run(async () => {
        if (!current.current.readError || !current.current.gate || current.current.operation) return;
        update((value) => ({ ...value, gate: null, readError: '' }));
        await startQuickstartTurn();
      }),
    update,
    optimizePrompt: async (text: string, signal: AbortSignal) => {
      const available = await catalog.refetch();
      if (!available.data || available.error)
        throw new Error(
          locale === 'zh-CN' ? '无法读取工作区能力，请重试。' : 'Unable to load workspace capabilities. Retry.',
        );
      return optimizeBuilderPrompt({ ...input, model: input.models[0], catalog: available.data, text, signal });
    },
    reply: sendChatReply,
    resolve,
    confirm,
    startTemplate,
    restart: () => {
      if (current.current.operation || current.current.unconfirmedMessage || lock.current) return false;
      update(() => newBuilderState(createDialogAgentConfig(blankAgentTemplate, locale, undefined, input.models[0])));
      return true;
    },
    recover,
    canAbandonPending: Boolean(state.operation && state.operation.id === unmatchedOperationId && !busy),
    abandonPending: () => {
      const operation = current.current.operation;
      if (!operation || operation.id !== unmatchedOperationId || lock.current) return;
      update((value) => {
        const tool = value.queue.find((call) => call.id === operation.toolId);
        const next = { ...value, operation: null };
        return tool
          ? toolResult(
              next,
              tool,
              'The user abandoned this pending save after no result was found. The write outcome remains unconfirmed; check resources before explicitly retrying.',
              true,
            )
          : next;
      });
      setUnmatchedOperationId('');
      setError('');
    },
    selectEnvironment,
    editDraft,
    draftEditing,
    setDraftEditing,
    credentialDone,
    closeTest,
    observeTest: (summary: string) => {
      testEvents.current = summary;
    },
    next: completeOfferNextStep,
    resume: () => run(() => startQuickstartTurn()),
    cancel: () => controller.current?.abort(),
  };
}
export type Builder = ReturnType<typeof useBuilder>;
