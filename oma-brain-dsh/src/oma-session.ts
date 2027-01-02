import { sessionBilling } from "./billing.ts";
import type { Context } from "@deepseek-ai/cordis";
import { OmaApi } from "./api.ts";
import { externalMcpFetch } from "./external-mcp/proxy.ts";
import * as OmaSandboxProvider from "./oma-sandbox/index.ts";
import { validateAssignment, validateToolPermissions, validateModels, type Assignment } from "./assignment.ts";
import { validateCustomTools } from "./custom-tools/index.ts";
import type { CcrSession } from "./ccrv2/index.ts";
import { childSystemPrompt, rootSystemPrompt } from "./prompt/assemble.ts";
import * as LlmAiSdk from "./llm-ai-sdk/index.ts";
import { omaModelOptions } from "./model.ts";
import { configureOmaModel, reasoningEffortFor } from "./model-configs.ts";
import { SandboxCalls } from "./oma-sandbox/client.ts";
import { recoverSandboxCalls } from "./oma-sandbox/recovery.ts";
import { WebClient } from "./web-tools/client.ts";
import { PortUrlClient } from "./port-tools/client.ts";
import * as HostTools from "./host-tools.ts";
import * as Skills from "./skills/index.ts";

/** Bind OMA credentials and launch metadata before opening the protocol bridge. */
export function createOmaSession(
  ctx: Context,
  api: OmaApi,
  assignment: Assignment,
): CcrSession {
  validateAssignment(assignment);
  api.assignments.set(assignment.session_id, assignment);
  const provider = `oma:${assignment.session_id}`;
  return ctx.ccrv2.createSession({
    id: assignment.session_id,
    provider,
    recoverSandboxCalls: (id, signal, mcp, threadId, recovery) => recoverSandboxCalls(
      ctx, new SandboxCalls(api, assignment.session_id), id, signal, threadId, recovery, mcp,
      new Set((assignment.launch.custom_tools ?? []).map((tool) => tool.name)),
    ),
    configureModel: call => configureOmaModel(assignment, provider, call),
    model: assignment.launch.model,
    modelEffort: assignment.launch.model_effort,
    modelEfforts: (model) => assignment.launch.models?.[model]?.efforts,
    retainModelEffort: (model, effort) => {
      const current = assignment.launch.models?.[model];
      if (!current) return;
      const efforts = current.efforts ?? [];
      if (!efforts.includes(effort)) current.efforts = [...efforts, effort];
    },
    reasoningEffort: reasoningEffortFor(assignment.launch.model_effort, assignment.launch.models?.[assignment.launch.model]?.efforts),
    workDir: assignment.launch.work_dir,
    tools: assignment.launch.tools,
    customTools: assignment.launch.custom_tools ?? [],
    externalMcpConfig: assignment.external_mcp_config,
    externalMcpFetch: externalMcpFetch(api, assignment.session_id),
    threadMcpContext: async (threadId) => {
      const context = await omaToolContext(api, assignment.session_id, threadId);
      return {
        config: context.mcp_config,
        fetcher: externalMcpFetch(api, assignment.session_id, threadId),
        customTools: context.custom_tools ?? [],
      };
    },
    refreshTools: async (signal) => {
      const context = await omaToolContext(api, assignment.session_id, undefined, signal);
      return {
        tools: context.runtime_tools,
        externalMcpConfig: context.mcp_config,
        customTools: context.custom_tools ?? [],
      };
    },
    toolPermissions: { ...assignment.launch.tool_permissions },
    refreshSessionContext: async (signal, threadId) => {
      const response = await api.request(`/v2/sessions/${encodeURIComponent(assignment.session_id)}`,
        assignment.ingress_token, "GET", undefined, threadId ? { "X-OMA-Session-Thread-ID": threadId } : undefined, signal);
      const models = response.session_context?.models;
      validateModels(models);
      const billing = sessionBilling(response.session_context?.billing);
      assignment.launch.billing = billing;
      const permissions = response.session_context?.runtime_tool_permissions;
      validateToolPermissions(permissions);
      assignment.launch.models = models;
      return { toolPermissions: permissions };
    },
    systemPrompt: rootSystemPrompt(assignment.launch),
    subagentSystemPrompt: (thread) => childSystemPrompt(assignment.launch, thread),
    setup: async (scope) => {
      await scope.plugin(LlmAiSdk, { providers: [provider],
        adapter: omaModelOptions(api, scope.get("attachments"), () => assignment.session_id) });
      await scope.plugin(OmaSandboxProvider, { api, sessionId: assignment.session_id });
    },
    setupTools: async (scope, bridge, tools, threadId, permissions) => {
      await scope.plugin(Skills, { api, sessionId: assignment.session_id, threadId, workDir: assignment.launch.work_dir });
      return scope.plugin(HostTools, {
        web: new WebClient(api, assignment.session_id, scope.get("sandboxExecutor"), threadId),
        ports: new PortUrlClient(api, assignment.session_id, threadId), bridge, tools, permissions,
      });
    },
    subagents: assignment.launch.subagents,
    modelMessageID: (id) => api.modelResponses.get(id),
    modelRequestID: (id) => api.modelRequestIDs.get(id),
    bindThread: (id) => {
      api.modelSessions.set(id, assignment.session_id);
      return () => { api.modelSessions.delete(id); api.modelResponses.delete(id); api.modelRequestIDs.delete(id); };
    },
  });
}

async function omaToolContext(api: OmaApi, sessionId: string, threadId?: string, signal?: AbortSignal) {
  const response = await api.request(`/v2/sessions/${encodeURIComponent(sessionId)}`,
    api.assignment(sessionId).ingress_token, "GET", undefined,
    threadId ? { "X-OMA-Session-Thread-ID": threadId } : undefined, signal);
  const context = response.session_context;
  if (!context || typeof context !== "object" || Array.isArray(context)
    || !Array.isArray(context.runtime_tools) || context.runtime_tools.some((tool: unknown) => typeof tool !== "string")
    || !context.mcp_config || typeof context.mcp_config !== "object" || Array.isArray(context.mcp_config))
    throw new Error("Invalid current session tool context");
  validateModels(context.models);
  validateCustomTools(context.custom_tools);
  api.assignment(sessionId).launch.models = context.models;
  return context;
}
