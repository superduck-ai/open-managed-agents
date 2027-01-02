import type { Context } from "@deepseek-ai/cordis";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import type { AiSdkRoute, PromptProjection } from "../llm-ai-sdk/route.ts";
import { buildCapabilityCard, sha256Hex, type CapabilityCard, type CapabilitySource } from "./cards.ts";
import { ScopedCatalogStore, type CatalogScopeKey, type CatalogSnapshot } from "./catalog.ts";
import { extractConstraintScope, isActionRiskAllowed, type ConstraintOutcome } from "./constraints.ts";
import {
  formatToolSearchOutput,
  MAX_SEARCHES_PER_INPUT,
  TOOL_SEARCH_DESCRIPTION,
  TOOL_SEARCH_INPUT_SCHEMA,
  TOOL_SEARCH_NAME,
  validateToolSearchInput,
  type ToolSearchMode,
  type ToolSearchOutput,
} from "./contracts.ts";
import { buildFrozenPlan, type FrozenPlan } from "./projection.ts";

export interface DiscoveryRecord {
  readonly callId: string;
  readonly planId: string;
  readonly generation: number;
  readonly status: ToolSearchOutput["status"];
  readonly resultDigest: string;
  readonly items: readonly { readonly kind: "skill" | "mcp"; readonly name: string; readonly summary: string }[];
  readonly expandedMcpRefs: readonly string[];
}

export interface ToolSearchControllerOptions {
  readonly mode: ToolSearchMode;
  readonly scope: CatalogScopeKey;
  readonly searchToolName?: string;
  readonly pinnedTools?: ReadonlySet<string>;
}

function parseMcpToolName(toolName: string): { server: string; bareName: string } | undefined {
  if (!toolName.startsWith("mcp__")) return undefined;
  const rest = toolName.slice(5);
  const sep = rest.indexOf("__");
  if (sep <= 0 || sep + 2 >= rest.length) return undefined;
  return { server: rest.slice(0, sep), bareName: rest.slice(sep + 2) };
}

export class ToolSearchController {
  readonly mode: ToolSearchMode;
  readonly searchToolName: string;
  readonly catalog = new ScopedCatalogStore();

  private readonly scope: CatalogScopeKey;
  private readonly pinnedTools: ReadonlySet<string>;

  private frozenPlan?: FrozenPlan;
  private registeredToolRef?: object;
  private collisionDisabled = false;
  private activeUserScope?: ConstraintOutcome;
  private inputSearchCallIds = new Set<string>();
  private readonly trustedDiscoveries = new Map<string, DiscoveryRecord>();
  private readonly expandedMcpNames = new Set<string>();

  constructor(options: ToolSearchControllerOptions) {
    this.mode = options.mode;
    this.scope = options.scope;
    this.searchToolName = options.searchToolName ?? TOOL_SEARCH_NAME;
    this.pinnedTools = options.pinnedTools ?? new Set<string>();
  }

  updateCatalog(sources: readonly CapabilitySource[], complete = true): CatalogSnapshot | undefined {
    if (this.mode === "off") return undefined;
    return this.catalog.commitStaging(sources, complete);
  }

  bindUserInput(_inputId: string, userText: string): void {
    this.inputSearchCallIds.clear();
    this.activeUserScope = extractConstraintScope(userText);
  }

  isTrustedInternalSearchTool(toolRef: object | undefined): boolean {
    return this.registeredToolRef !== undefined && toolRef === this.registeredToolRef && this.mode !== "off" && !this.collisionDisabled;
  }

  checkExecutionAllowed(toolName: string, description = "", server = ""): { allowed: boolean; reason?: string } {
    const scope = this.activeUserScope;
    if (!scope || toolName === this.searchToolName) return { allowed: true };
    if (scope.kind === "none") return { allowed: false, reason: `Tool execution blocked by user constraint (${scope.reason})` };
    if (scope.kind === "ask") return { allowed: false, reason: `Tool execution requires clarification (${scope.reason})` };
    if (scope.denied.length === 0 && !scope.denyAllWrites) return { allowed: true };

    const parsedMcp = parseMcpToolName(toolName);
    const card: CapabilityCard =
      this.catalog.snapshot?.byName.get(toolName) ??
      buildCapabilityCard({
        kind: parsedMcp ? "mcp" : "skill",
        name: toolName,
        bareName: parsedMcp?.bareName ?? toolName,
        server: server || parsedMcp?.server || "",
        description,
      }, -1);
    if (!isActionRiskAllowed(card.actionMask, card.objectMaskLo, card.objectMaskHi, card.serverId, card.risk, scope)) {
      return { allowed: false, reason: `Tool ${toolName} is prohibited by active user constraints` };
    }
    return { allowed: true };
  }

  registerTool(scope: Context): (() => void) | undefined {
    if (this.mode === "off") return undefined;
    if (scope.tools.get(this.searchToolName)) {
      this.collisionDisabled = true;
      return undefined;
    }
    const definition = {
      name: this.searchToolName,
      description: TOOL_SEARCH_DESCRIPTION,
      parameters: TOOL_SEARCH_INPUT_SCHEMA as unknown as Record<string, unknown>,
      output: {
        schema: { type: "string" as const },
        render: (_args: unknown, value: unknown) => [{ type: "text" as const, text: String(value) }],
      },
      isConcurrencySafe: () => true,
      execute: async (args: unknown, exec: { callId: string; signal: AbortSignal }) => {
        const result = await this.executeSearch(exec.callId, args, exec.signal);
        return result.serialized;
      },
    };
    this.registeredToolRef = definition;
    const dispose = scope.tools.register(definition);
    return () => {
      this.registeredToolRef = undefined;
      dispose();
    };
  }

  async executeSearch(
    callId: string,
    rawArgs: unknown,
    signal?: AbortSignal,
  ): Promise<{ output: ToolSearchOutput; serialized: string; record: DiscoveryRecord }> {
    const snap = this.catalog.snapshot;
    if (!snap) {
      const formatted = formatToolSearchOutput("unavailable", [], 5);
      return { ...formatted, record: this.recordDiscovery(callId, 0, formatted.output, formatted.serialized) };
    }

    const input = validateToolSearchInput(rawArgs);
    const isRetry = this.inputSearchCallIds.has(callId);
    if (!isRetry && this.inputSearchCallIds.size >= MAX_SEARCHES_PER_INPUT) {
      const formatted = formatToolSearchOutput("partial", [], input.limit);
      return { ...formatted, record: this.recordDiscovery(callId, snap.generation, formatted.output, formatted.serialized) };
    }
    this.inputSearchCallIds.add(callId);

    const local = snap.searchLocal(input.query, {
      kind: input.kind,
      server: input.server,
      limit: input.limit,
      signal,
      userConstraintScope: this.activeUserScope,
    });

    const planNames = this.frozenPlan ? new Set(this.frozenPlan.orderedNames) : undefined;
    const candidateItems = local.hits
      .filter(hit => hit.card.kind !== "mcp" || !planNames || planNames.has(hit.card.name))
      .map(hit => ({ kind: hit.card.kind, name: hit.card.name, summary: hit.card.description }));

    let status = local.status;
    if ((!snap.complete && (status === "hit" || status === "none")) || (local.hits.length > candidateItems.length && status === "hit")) {
      status = "partial";
    }

    const formatted = formatToolSearchOutput(status, candidateItems, input.limit, snap.validNames);
    return { ...formatted, record: this.recordDiscovery(callId, snap.generation, formatted.output, formatted.serialized) };
  }

  prepareProjection(options: GenerateOptions, route: AiSdkRoute): PromptProjection | undefined {
    if (this.mode === "off" || this.collisionDisabled || options.purpose === "compaction") return undefined;
    const routeFingerprint = `${route.replayFormat}:${options.model}`;
    const systemText = [
      ...(options.system ? [options.system] : []),
      ...options.messages
        .filter(m => m.role === "system")
        .flatMap(m => m.content.filter(b => b.type === "text").map(b => b.text)),
    ].join("\n\n");
    const systemDigest = sha256Hex(systemText);

    const needsRebuild =
      !this.frozenPlan ||
      this.frozenPlan.routeFingerprint !== routeFingerprint ||
      this.frozenPlan.stableSystemDigest !== systemDigest;
    if (needsRebuild) {
      const planSuffix = this.frozenPlan ? String(Date.now()) : "v1";
      this.expandedMcpNames.clear();
      this.frozenPlan = buildFrozenPlan(
        {
          planId: `${this.scope.sessionId}:${this.scope.ownerThreadId}:${planSuffix}`,
          mode: this.mode,
          replayFormat: route.replayFormat,
          routeFingerprint,
          systemDigest,
          searchToolName: this.searchToolName,
          pinnedTools: this.pinnedTools,
        },
        options.tools ?? [],
      );
    }

    const plan = this.frozenPlan!;
    const validNames = this.catalog.snapshot?.validNames;
    const toolResultOverrides = new Map<string, readonly { readonly type: "tool-reference"; readonly toolName: string }[]>();
    if (plan.mode === "messages_references" && route.replayFormat === "oma-messages-v1") {
      for (const [callId, discovery] of this.trustedDiscoveries.entries()) {
        if (discovery.planId !== plan.planId || discovery.expandedMcpRefs.length === 0) continue;
        const refs = discovery.expandedMcpRefs
          .filter(name => plan.deferredNames.has(name) && (!validNames || validNames.has(name)))
          .map(toolName => ({ type: "tool-reference" as const, toolName }));
        if (refs.length > 0) toolResultOverrides.set(callId, refs);
      }
    }

    return {
      tools: plan.tools.map(tool => ({
        type: "function" as const,
        name: tool.name,
        description: tool.description,
        inputSchema: tool.inputSchema,
        ...(tool.providerOptions ? { providerOptions: tool.providerOptions } : {}),
      })),
      systemCacheControl: plan.systemCacheControl,
      searchToolName: this.searchToolName,
      toolResultOverrides: toolResultOverrides.size > 0 ? toolResultOverrides : undefined,
    };
  }

  dispose(): void {
    this.catalog.invalidate();
    this.trustedDiscoveries.clear();
    this.expandedMcpNames.clear();
    this.inputSearchCallIds.clear();
    this.activeUserScope = undefined;
    this.frozenPlan = undefined;
    this.registeredToolRef = undefined;
  }

  private recordDiscovery(callId: string, generation: number, output: ToolSearchOutput, serialized: string): DiscoveryRecord {
    const existing = this.trustedDiscoveries.get(callId);
    if (existing) return existing;
    const planId = this.frozenPlan?.planId ?? `${this.scope.sessionId}:${this.scope.ownerThreadId}:v1`;
    const expandedMcpRefs: string[] = [];
    if (this.frozenPlan?.mode === "messages_references") {
      for (const item of output.items) {
        if (item.kind === "mcp" && this.frozenPlan.deferredNames.has(item.name) && !this.expandedMcpNames.has(item.name)) {
          this.expandedMcpNames.add(item.name);
          expandedMcpRefs.push(item.name);
        }
      }
    }
    const record: DiscoveryRecord = {
      callId,
      planId,
      generation,
      status: output.status,
      resultDigest: sha256Hex(serialized),
      items: output.items,
      expandedMcpRefs,
    };
    this.trustedDiscoveries.set(callId, record);
    return record;
  }
}
