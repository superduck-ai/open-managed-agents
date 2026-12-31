import { requiredEnvironmentPackages } from './environmentRequirements';
import { quickstartChatReplyToolResult, type QuickstartToolExecutionResult } from '../chatModel';
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { queryOptions, useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query';
import { useI18n, type Locale } from '../../../../shared/i18n';
import type { CreateAgentInput } from '../../types';
import { errorMessage } from '../../utils';
import { loadBuilderCatalog, type BuilderCatalog } from './catalog';
import { loadQuickstartEnvironmentsPage } from '../api';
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
import type { BuilderVaultOption } from './dispatch';

function blankBuilderConfig(locale: Locale, modelID = ''): CreateAgentInput {
  const zh = locale === 'zh-CN';
  return {
    name: zh ? '未命名 Agent' : 'Untitled agent',
    description: zh ? '内置核心工具集的空白起点，可按需自行配置。' : 'A blank starting point with the core toolset.',
    model: modelID,
    system: zh
      ? '你是一个通用 Agent：可以检索资料、写代码、跑命令，并用已连接的工具把用户任务认真完成。'
      : "You are a general-purpose agent that can research, write code, run commands, and use connected tools to complete the user's task end to end.",
    mcp_servers: [],
    tools: [
      {
        type: 'agent_toolset_20260401',
        configs: [
          {
            name: 'ask_user_question',
            enabled: false,
            permission_policy: { type: 'always_allow' },
          },
        ],
      },
    ],
    skills: [],
  };
}

type BuilderInput = { accountId: string; workspaceId: string; orgUuid: string; models: string[] };

function awaitWithAbort<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
  if (!signal) return promise;
  signal.throwIfAborted();
  return new Promise<T>((resolve, reject) => {
    const onAbort = () => reject(signal.reason);
    signal.addEventListener('abort', onAbort, { once: true });
    promise.then(resolve, reject).finally(() => signal.removeEventListener('abort', onAbort));
  });
}

export function useBuilder(input: BuilderInput) {
  const { locale } = useI18n();
  const queryClient = useQueryClient();
  const key = builderStorageKey(input.accountId, input.workspaceId);
  const catalogQueryKey = ['builder-catalog', input.accountId, input.workspaceId] as const;
  const [saved, setState] = useState(() => loadBuilderState(key));
  const model = input.models[0];
  const state = useMemo(() => saved ?? newBuilderState(blankBuilderConfig(locale, model)), [saved, locale, model]);
  const current = useRef(state);
  useLayoutEffect(() => {
    if (!saved) current.current = state;
  }, [saved, state]);
  const mounted = useRef(true);
  const lock = useRef(false);
  const controller = useRef<AbortController | null>(null);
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
  const testEvents = useRef('');
  const catalogOptions = queryOptions({
    queryKey: catalogQueryKey,
    queryFn: ({ signal }) => loadBuilderCatalog(input.orgUuid, input.workspaceId, signal),
    retry: false,
  });
  const catalog = useQuery(catalogOptions);
  const pagesKey = ['builder-environments', key, state.gate?.id, catalog.data?.environmentsNextPage];
  const more = useInfiniteQuery({
    queryKey: pagesKey,
    enabled: false,
    retry: false,
    gcTime: 0,
    initialPageParam: catalog.data?.environmentsNextPage,
    queryFn: ({ pageParam, signal }) => loadQuickstartEnvironmentsPage(input.workspaceId, pageParam, signal),
    getNextPageParam: ({ nextPage }, _pages, _cursor, cursors) =>
      nextPage && !cursors.includes(nextPage) ? nextPage : undefined,
  });
  function isActionActive(action: AbortController | null) {
    return Boolean(mounted.current && action && !action.signal.aborted && controller.current === action);
  }
  async function ensureCatalog(signal?: AbortSignal): Promise<BuilderCatalog> {
    signal?.throwIfAborted();
    return queryClient.ensureQueryData(catalogOptions);
  }
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      controller.current?.abort();
    };
  }, []);
  const activeVaultGateKey = ['pick_vault', 'select_vault'].includes(state.gate?.name ?? '')
    ? `${input.workspaceId}:${state.gate?.id ?? ''}:${vaultRevision}`
    : '';
  useEffect(() => {
    if (!catalog.data || !activeVaultGateKey) return;
    let active = true;
    const vaultController = new AbortController();
    setVaultsLoading(true);
    setVaultsError('');
    void import('./api')
      .then(({ authenticationServers, loadBuilderVaults }) => {
        const servers = authenticationServers(state.savedConfig ?? state.config, catalog.data!);
        return loadBuilderVaults(input.workspaceId, servers, vaultController.signal);
      })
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
    if (current.current.gate?.name === 'pick_environment') void queryClient.cancelQueries({ queryKey: pagesKey });
    lock.current = true;
    controller.current = new AbortController();
    setBusy(true);
    setError('');
    try {
      await action();
    } catch (cause) {
      if (
        isActionActive(controller.current) &&
        (cause as Error).name !== 'AbortError' &&
        cause !== queryClient.getQueryState(catalogQueryKey)?.error
      )
        setError(errorMessage(cause));
    } finally {
      lock.current = false;
      if (mounted.current) {
        setBusy(false);
        setPartial('');
      }
    }
  }
  async function prepareTool(tool: BuilderTool, catalog: BuilderCatalog, signal?: AbortSignal) {
    const { prepareBuilderTool } = await awaitWithAbort(import('./dispatch'), signal);
    return awaitWithAbort(
      prepareBuilderTool({
        state: current.current,
        tool,
        catalog,
        models: input.models,
        workspaceId: input.workspaceId,
        signal,
      }),
      signal,
    );
  }
  async function executeQuickstartTool(call: BuilderTool): Promise<QuickstartToolExecutionResult | null> {
    const action = controller.current;
    const loadedCatalog = await ensureCatalog(action?.signal);
    if (!isActionActive(action)) return null;
    try {
      const prepared = await prepareTool(call, loadedCatalog, action?.signal);
      if (!isActionActive(action)) return null;
      if (prepared.vaults) setVaults(prepared.vaults);
      update((value) => ({ ...value, ...prepared.patch, ...(prepared.gate ? { gate: call } : {}) }));
      if (prepared.gate) return null;
      return {
        content: typeof prepared.result === 'string' ? prepared.result : JSON.stringify(prepared.result ?? null),
      };
    } catch (cause) {
      if ((cause as Error).name === 'AbortError' || !isActionActive(action)) return null;
      if ((cause as Error).name === 'BuilderCredentialReadError') {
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
      const [{ builderSystem, builderTools }, { builderBackend }, { streamBuilderTurn }, { quickstartTurnMessages }] =
        await awaitWithAbort(
          Promise.all([import('./prompt'), import('./api'), import('./protocol'), import('../chatModel')]),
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
    const action = controller.current;
    const [
      {
        BuilderVersionConflictError,
        operationKind,
        prepareBuilderMutation,
        reloadBuilderAgent,
        savedBuilderOperationResult,
      },
      { authenticationServers },
    ] = await awaitWithAbort(Promise.all([import('./mutations'), import('./api')]), action?.signal);
    if (!isCurrentWrite(action, tool)) return;
    const operation = { id: crypto.randomUUID(), kind: operationKind(tool), toolId: tool.id };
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
      const prepared = await prepareTool(tool, catalog.data, controller.current?.signal);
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
  async function saveAndContinue(tool: BuilderTool) {
    const action = controller.current;
    await write(tool);
    if (!isActionActive(action)) return;
    await catalog.refetch();
    await startQuickstartTurn();
  }
  const confirm = () =>
    run(async () => {
      const action = controller.current;
      const tool = current.current.gate;
      if (!tool || current.current.operation || draftEditing) return;
      const loadedCatalog = await ensureCatalog(action?.signal);
      if (!isActionActive(action)) return;
      const prepared = await prepareTool(tool, loadedCatalog, action?.signal);
      if (!isActionActive(action)) return;
      if (!prepared.gate) {
        update((value) => toolResult({ ...value, ...prepared.patch }, tool, prepared.result));
        await startQuickstartTurn();
        return;
      }
      if (prepared.patch) update((value) => ({ ...value, ...prepared.patch }));
      await saveAndContinue(tool);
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
      await saveAndContinue(tool);
    });
  const recover = () =>
    run(async () => {
      const tool = current.current.queue.find((item) => item.id === current.current.operation?.toolId);
      setUnmatchedOperationId('');
      const [
        { BuilderOperationNotFoundError, recoverBuilderOperation },
        { operationKind, savedBuilderOperationResult },
      ] = await Promise.all([import('./api'), import('./mutations')]);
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
      const { selectBuilderEnvironment } = await awaitWithAbort(import('./api'), action?.signal);
      if (!isActionActive(action) || current.current.gate?.id !== tool.id) return;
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
      const { authenticationServers, missingBuilderCredentials } = await import('./api');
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
    more,
    hasMoreEnvironments: more.data ? more.hasNextPage : Boolean(catalog.data?.environmentsNextPage),
    entryBlocked: busy || catalog.isError || Boolean(state.operation) || Boolean(state.unconfirmedMessage),
    retryVaults: () => setVaultRevision((value) => value + 1),
    retryRead: () =>
      run(async () => {
        if (!current.current.readError || !current.current.gate || current.current.operation) return;
        update((value) => ({ ...value, gate: null, readError: '' }));
        await startQuickstartTurn();
      }),
    update,
    optimizePrompt: async (text: string, signal: AbortSignal) => {
      const [available, { optimizeBuilderPrompt }] = await Promise.all([catalog.refetch(), import('./optimizePrompt')]);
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
      update(() => newBuilderState(blankBuilderConfig(locale, input.models[0])));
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
    cancel: () => {
      controller.current?.abort();
      void queryClient.cancelQueries({ queryKey: pagesKey });
      if (lock.current) void queryClient.cancelQueries({ queryKey: catalogQueryKey });
    },
  };
}
export type Builder = ReturnType<typeof useBuilder>;
