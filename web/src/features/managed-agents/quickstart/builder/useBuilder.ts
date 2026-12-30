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

type BuilderRuntime = typeof import('./runtime');

let builderRuntimePromise: Promise<BuilderRuntime> | null = null;
let resolvedBuilderRuntime: BuilderRuntime | null = null;

export function loadBuilderRuntime(): Promise<BuilderRuntime> {
  if (resolvedBuilderRuntime) {
    return Promise.resolve(resolvedBuilderRuntime);
  }
  if (!builderRuntimePromise) {
    builderRuntimePromise = import('./runtime')
      .then((module) => {
        resolvedBuilderRuntime = module;
        return module;
      })
      .catch((error) => {
        builderRuntimePromise = null;
        throw error;
      });
  }
  return builderRuntimePromise;
}

const BUILDER_CATALOG_STALE_TIME_MS = 60_000;
const PENDING_BUILDER_MODEL = '__pending__';

type BuilderInput = {
  accountId: string;
  workspaceId: string;
  orgUuid: string;
  models: string[];
  ensureModels?: () => Promise<string[]>;
  active?: boolean;
};
export function useBuilder(input: BuilderInput) {
  const { locale } = useI18n();
  const key = builderStorageKey(input.accountId, input.workspaceId);
  const [state, setState] = useState(
    () =>
      loadBuilderState(key) ??
      newBuilderState(
        createDialogAgentConfig(blankAgentTemplate, locale, undefined, input.models[0] || PENDING_BUILDER_MODEL),
      ),
  );
  const modelsRef = useRef(input.models);
  modelsRef.current = input.models;
  const primaryModel = input.models[0];
  const current = useRef(state);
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
  const testEvents = useRef('');
  const queryClient = useQueryClient();
  const catalogKey = ['builder-catalog', input.accountId, input.workspaceId] as const;
  const catalog = useQuery({
    queryKey: catalogKey,
    queryFn: async ({ signal }) => {
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      return runtime.loadBuilderCatalog(input.orgUuid, input.workspaceId, signal);
    },
    enabled: input.active ?? true,
    staleTime: BUILDER_CATALOG_STALE_TIME_MS,
    retry: false,
  });
  const catalogDataRef = useRef(catalog.data);
  catalogDataRef.current = catalog.data;
  async function ensureModels() {
    if (modelsRef.current.length > 0) return modelsRef.current;
    const loaded = (await input.ensureModels?.()) ?? [];
    if (loaded.length > 0) {
      modelsRef.current = loaded;
    }
    return loaded;
  }
  async function ensureCatalog() {
    if (catalogDataRef.current) return catalogDataRef.current;
    const loaded = await queryClient.fetchQuery({
      queryKey: catalogKey,
      queryFn: async ({ signal }) => {
        const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
        return runtime.loadBuilderCatalog(input.orgUuid, input.workspaceId, signal);
      },
      staleTime: BUILDER_CATALOG_STALE_TIME_MS,
    });
    catalogDataRef.current = loaded;
    return loaded;
  }
  useEffect(() => {
    if (!primaryModel || current.current.initialized) return;
    const currentModel = current.current.config.model;
    const currentModelId = typeof currentModel === 'string' ? currentModel : currentModel.id;
    if (currentModelId === primaryModel) return;
    const next = newBuilderState(createDialogAgentConfig(blankAgentTemplate, locale, undefined, primaryModel));
    current.current = next;
    setState(next);
  }, [primaryModel, locale]);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      controller.current?.abort();
    };
  }, []);
  useEffect(() => {
    if (!catalog.data || !['pick_vault', 'select_vault'].includes(state.gate?.name ?? '')) return;
    const vaultController = new AbortController();
    let active = true;
    setVaultsLoading(true);
    setVaultsError('');
    void loadBuilderRuntime()
      .then((runtime) => {
        if (!active || vaultController.signal.aborted) return null;
        const servers = runtime.authenticationServers(state.savedConfig ?? state.config, catalog.data!);
        return runtime.loadBuilderVaults(input.workspaceId, servers, vaultController.signal);
      })
      .then((options) => {
        if (active && options) {
          setVaults(options);
          setVaultsLoading(false);
        }
      })
      .catch((cause) => {
        if (active && !vaultController.signal.aborted) {
          setVaultsError(errorMessage(cause));
          setVaultsLoading(false);
        }
      });
    return () => {
      active = false;
      vaultController.abort();
    };
  }, [state.gate?.id, catalog.data, input.workspaceId, vaultRevision]);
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
    const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
    const [resolvedModels, loadedCatalog] = await Promise.all([
      ensureModels(),
      catalogDataRef.current ? Promise.resolve(catalogDataRef.current) : ensureCatalog(),
    ]);
    try {
      const prepared = await runtime.prepareBuilderTool({
        state: current.current,
        tool: call,
        catalog: loadedCatalog,
        models: resolvedModels,
        workspaceId: input.workspaceId,
      });
      if (!mounted.current || controller.current?.signal.aborted) return null;
      if (prepared.vaults) setVaults(prepared.vaults);
      update((value) => ({ ...value, ...prepared.patch, ...(prepared.gate ? { gate: call } : {}) }));
      if (prepared.gate) return null;
      return {
        content: typeof prepared.result === 'string' ? prepared.result : JSON.stringify(prepared.result ?? null),
      };
    } catch (cause) {
      if (cause instanceof runtime.BuilderCredentialReadError) {
        update((value) => ({ ...value, gate: call, readError: errorMessage(cause) }));
        return null;
      }
      return { content: errorMessage(cause), isError: true };
    }
  }
  async function fetchNextTurn(
    runtime: BuilderRuntime,
    loadedCatalog: Awaited<ReturnType<typeof ensureCatalog>>,
    resolvedModels: string[],
  ) {
    controller.current?.abort();
    const turnController = new AbortController();
    controller.current = turnController;
    const value = current.current;
    const baseMessages = quickstartTurnMessages(value.messages, {
      step: value.step,
      wantsSchedule: value.wantsSchedule,
      config: value.config,
      modelID: resolvedModels[0],
      locale,
    });
    const turn = await runtime.streamBuilderTurn({
      ...input,
      model: resolvedModels[0],
      backend: runtime.builderBackend(resolvedModels[0], loadedCatalog),
      system: runtime.builderSystem(
        value,
        locale,
        resolvedModels,
        loadedCatalog.skills,
        value.sessionID && !value.testClosed ? testEvents.current : '',
        loadedCatalog.agents,
        loadedCatalog.capabilities,
      ),
      tools: runtime.builderTools(resolvedModels),
      messages: baseMessages,
      signal: turnController.signal,
      onText: (text) => {
        if (mounted.current && !turnController.signal.aborted) setPartial(text);
      },
    });
    if (!mounted.current || turnController.signal.aborted) return null;
    update((prev) => ({ ...prev, messages: [...prev.messages, turn.message], queue: turn.tools }));
    setPartial('');
    return turn.tools;
  }
  async function startQuickstartTurn(round = 0): Promise<void> {
    const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
    const [resolvedModels, loadedCatalog] = await Promise.all([
      ensureModels(),
      catalogDataRef.current ? Promise.resolve(catalogDataRef.current) : ensureCatalog(),
    ]);
    if (!mounted.current || current.current.operation || current.current.gate) return;
    if (round >= 16) throw new Error('The builder paused after several steps. Continue to resume.');
    let toolCalls = current.current.queue;
    if (!toolCalls.length) {
      const nextCalls = await fetchNextTurn(runtime, loadedCatalog, resolvedModels);
      if (!nextCalls) return;
      toolCalls = nextCalls;
    }
    let hasAwaitingTool = false;
    for (const call of toolCalls) {
      if (!mounted.current || controller.current?.signal.aborted) return;
      const result = await executeQuickstartTool(call);
      if (!result) {
        hasAwaitingTool = true;
        break;
      }
      update((value) => toolResult(value, call, result.content, result.isError));
    }
    if (toolCalls.length && !hasAwaitingTool) await startQuickstartTurn(round + 1);
  }
  function sendChatReply(text: string) {
    const trimmedReply = text.trim();
    if (!trimmedReply) return Promise.resolve();
    return run(async () => {
      if (current.current.operation) throw new Error('Check the pending save before continuing.');
      const currentModel = current.current.config.model;
      const currentModelId = typeof currentModel === 'string' ? currentModel : currentModel.id;
      const resolvedModelId =
        currentModelId === PENDING_BUILDER_MODEL ? ((await ensureModels())[0] ?? currentModelId) : currentModelId;
      update((value) => {
        const call = value.gate;
        if (!call && value.queue.length) throw new Error('Continue the pending tools before sending a message.');
        const base =
          resolvedModelId && resolvedModelId !== currentModelId
            ? { ...value, config: { ...value.config, model: resolvedModelId } }
            : value;
        const next = call ? toolResult(base, call, quickstartChatReplyToolResult(call, trimmedReply, locale)) : base;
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
    const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
    const operation = { id: crypto.randomUUID(), kind: runtime.operationKind(tool), toolId: tool.id };
    const action = controller.current;
    try {
      const sendMutation = await runtime.prepareBuilderMutation(
        current.current,
        tool,
        operation.id,
        input.workspaceId,
        input.orgUuid,
      );
      if (!isCurrentWrite(action, tool)) return;
      update((value) => ({ ...value, operation }));
      const patch = await sendMutation();
      const loadedCatalog = catalogDataRef.current;
      if (patch.config && loadedCatalog && !runtime.authenticationServers(patch.config, loadedCatalog).length) {
        patch.vaults = [];
        patch.skippedServers = [];
      }
      if (!mounted.current) return;
      update((value) =>
        toolResult({ ...value, ...patch, operation: null }, tool, {
          saved: true,
          ...runtime.savedBuilderOperationResult(operation.kind, { ...value, ...patch }),
        }),
      );
    } catch (cause) {
      if (!mounted.current) return;
      const status = typeof cause === 'object' && cause && 'status' in cause ? Number(cause.status) : 0;
      if (
        (cause instanceof runtime.BuilderVersionConflictError || status === 409) &&
        tool.name === 'build_agent_config'
      ) {
        update((value) => ({ ...value, operation: null }));
        const patch = await runtime.reloadBuilderAgent(current.current, input.workspaceId);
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
      if (value.agent || value.operation || value.gate?.name !== 'build_agent_config') return;
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      const [resolvedModels, loadedCatalog] = await Promise.all([
        ensureModels(),
        catalogDataRef.current ? Promise.resolve(catalogDataRef.current) : ensureCatalog(),
      ]);
      const tool = { ...value.gate, input: config };
      const prepared = await runtime.prepareBuilderTool({
        state: value,
        tool,
        catalog: loadedCatalog,
        models: resolvedModels,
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
      const tool = current.current.gate;
      if (!tool || current.current.operation || draftEditing) return;
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      const [resolvedModels, loadedCatalog] = await Promise.all([
        ensureModels(),
        catalogDataRef.current ? Promise.resolve(catalogDataRef.current) : ensureCatalog(),
      ]);
      const prepared = await runtime.prepareBuilderTool({
        state: current.current,
        tool,
        catalog: loadedCatalog,
        models: resolvedModels,
        workspaceId: input.workspaceId,
      });
      if (!mounted.current || controller.current?.signal.aborted) return;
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
      const resolvedModels = await ensureModels();
      const currentModelId = typeof config.model === 'string' ? config.model : config.model.id;
      const resolvedConfig =
        (!currentModelId || currentModelId === PENDING_BUILDER_MODEL || !resolvedModels.includes(currentModelId)) &&
        resolvedModels[0]
          ? { ...config, model: resolvedModels[0] }
          : config;
      const initial = newBuilderState(resolvedConfig);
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
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      const tool = current.current.queue.find((item) => item.id === current.current.operation?.toolId);
      setUnmatchedOperationId('');
      const recovered = await runtime.recoverBuilderOperation(current.current, input.workspaceId).catch((cause) => {
        if (mounted.current && cause instanceof runtime.BuilderOperationNotFoundError)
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
              ...runtime.savedBuilderOperationResult(runtime.operationKind(tool), restored),
            })
          : restored,
      );
      await catalog.refetch();
      await startQuickstartTurn();
    });
  const selectEnvironment = (id: string) =>
    run(async () => {
      const tool = current.current.gate;
      if (!tool) return;
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      const environment = await runtime.selectBuilderEnvironment(
        id,
        input.workspaceId,
        requiredEnvironmentPackages(current.current.savedConfig ?? current.current.config),
      );
      await completeAwaitingTool(
        tool,
        { ...environment, runtime_verified: false, selected: true },
        { ...invalidateBuilderTest(current.current), environment },
      );
    });
  const credentialDone = () =>
    run(async () => {
      const runtime = resolvedBuilderRuntime ?? (await loadBuilderRuntime());
      const loadedCatalog = catalogDataRef.current ?? (await ensureCatalog());
      const tool = current.current.gate;
      if (!tool) return;
      const server = runtime
        .authenticationServers(current.current.savedConfig ?? current.current.config, loadedCatalog)
        .find((item) => item.name === tool.input.mcp_server_name);
      if (!server) throw new Error('This service is no longer configured.');
      const missing = await runtime.missingBuilderCredentials(
        { ...current.current, skippedServers: current.current.skippedServers.filter((url) => url !== server.url) },
        loadedCatalog,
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
    retryVaults: () => setVaultRevision((value) => value + 1),
    retryRead: () =>
      run(async () => {
        if (!current.current.readError || !current.current.gate || current.current.operation) return;
        update((value) => ({ ...value, gate: null, readError: '' }));
        await startQuickstartTurn();
      }),
    update,
    optimizePrompt: async (text: string, signal: AbortSignal) => {
      const [runtime, resolvedModels, available] = await Promise.all([
        loadBuilderRuntime(),
        ensureModels(),
        ensureCatalog().catch((cause) => {
          if (signal.aborted) throw cause;
          throw new Error(
            locale === 'zh-CN' ? '无法读取工作区能力，请重试。' : 'Unable to load workspace capabilities. Retry.',
          );
        }),
      ]);
      signal.throwIfAborted();
      return runtime.optimizeBuilderPrompt({
        ...input,
        model: resolvedModels[0],
        catalog: available,
        text,
        signal,
      });
    },
    reply: sendChatReply,
    resolve,
    confirm,
    startTemplate,
    restart: () => {
      if (current.current.operation || current.current.unconfirmedMessage || lock.current) return false;
      update(() =>
        newBuilderState(
          createDialogAgentConfig(blankAgentTemplate, locale, undefined, modelsRef.current[0] || PENDING_BUILDER_MODEL),
        ),
      );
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
