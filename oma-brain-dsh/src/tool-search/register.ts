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
import {
  GuardedDecisionRanker,
  LocalDeterministicRanker,
  type DecisionGuardConfig,
  type DecisionRanker,
} from "./decision-ranker.ts";
import {
  buildFrozenPlan,
  PrefixInvarianceTracker,
  verifyPlanCompatibility,
  type FrozenPlan,
} from "./projection.ts";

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
  readonly decisionRanker?: DecisionRanker;
  readonly decisionConfig?: DecisionGuardConfig;
  readonly enableProjectionChannel?: boolean;
  readonly minSkillThreshold?: number;
  readonly minMcpThreshold?: number;
  readonly forceEnable?: boolean;
  readonly onDiscovery?: (record: DiscoveryRecord) => void;
}

export class ToolSearchController {
  readonly mode: ToolSearchMode;
  readonly searchToolName: string;
  readonly catalog: ScopedCatalogStore;
  readonly tracker = new PrefixInvarianceTracker();

  private readonly scope: CatalogScopeKey;
  private readonly pinnedTools: ReadonlySet<string>;
  private readonly decisionRanker: GuardedDecisionRanker;
  private readonly enableProjectionChannel: boolean;
  private readonly minSkillThreshold: number;
  private readonly minMcpThreshold: number;
  private readonly forceEnable: boolean;
  private readonly onDiscovery?: (record: DiscoveryRecord) => void;

  private frozenPlan?: FrozenPlan;
  private registeredToolRef?: object;
  private collisionDisabled = false;
  private activeUserScope?: ConstraintOutcome;
  private activeInputId = "";
  private inputSearchCallIds = new Set<string>();
  private readonly trustedDiscoveries = new Map<string, DiscoveryRecord>();
  private readonly expandedMcpNames = new Set<string>();

  constructor(options: ToolSearchControllerOptions) {
    this.mode = options.mode;
    this.scope = options.scope;
    this.searchToolName = options.searchToolName ?? TOOL_SEARCH_NAME;
    this.pinnedTools = options.pinnedTools ?? new Set<string>();
    this.enableProjectionChannel = options.enableProjectionChannel ?? false;
    this.minSkillThreshold = options.minSkillThreshold ?? 50;
    this.minMcpThreshold = options.minMcpThreshold ?? 20;
    this.forceEnable = options.forceEnable ?? false;
    this.onDiscovery = options.onDiscovery;
    this.catalog = new ScopedCatalogStore(options.scope);
    this.decisionRanker = new GuardedDecisionRanker(
      options.decisionRanker ?? new LocalDeterministicRanker(),
      options.decisionConfig ?? { mode: options.mode === "shadow" ? "shadow" : "off" },
    );
  }

  get plan(): FrozenPlan | undefined {
    return this.frozenPlan;
  }

  get isActive(): boolean {
    if (this.mode === "off" || this.collisionDisabled) return false;
    if (this.forceEnable) return true;
    const snap = this.catalog.snapshot;
    if (!snap) return false;
    let skills = 0;
    let mcps = 0;
    for (const card of snap.cards) {
      if (!card.enabled) continue;
      if (card.kind === "skill" && card.modelInvocable) skills++;
      else if (card.kind === "mcp") mcps++;
    }
    return skills >= this.minSkillThreshold || mcps >= this.minMcpThreshold;
  }

  updateCatalog(sources: readonly CapabilitySource[], complete = true): CatalogSnapshot | undefined {
    if (this.mode === "off") return undefined;
    return this.catalog.commitStaging(sources, {
      complete,
      enableProjectionChannel: this.enableProjectionChannel,
    });
  }

  bindUserInput(inputId: string, userText: string): void {
    this.activeInputId = inputId;
    this.inputSearchCallIds.clear();
    this.activeUserScope = extractConstraintScope(userText);
  }

  clearUserInput(): void {
    this.activeInputId = "";
    this.inputSearchCallIds.clear();
    this.activeUserScope = undefined;
  }

  isTrustedInternalSearchTool(toolRef: object | undefined): boolean {
    return this.registeredToolRef !== undefined && toolRef === this.registeredToolRef && this.mode !== "off" && !this.collisionDisabled;
  }

  isTrustedSearchCallId(callId: string): boolean {
    return this.trustedDiscoveries.has(callId);
  }

  getDiscovery(callId: string): DiscoveryRecord | undefined {
    return this.trustedDiscoveries.get(callId);
  }

  checkExecutionAllowed(toolName: string, description = "", server = ""): { allowed: boolean; reason?: string } {
    const scope = this.activeUserScope;
    if (!scope) return { allowed: true };
    if (toolName === this.searchToolName) return { allowed: true };
    if (scope.kind === "none") {
      return { allowed: false, reason: `Tool execution blocked by user constraint (${scope.reason})` };
    }
    if (scope.kind === "ask") {
      return { allowed: false, reason: `Tool execution requires clarification (${scope.reason})` };
    }
    if (scope.denied.length === 0 && !scope.denyAllWrites) {
      return { allowed: true };
    }
    const snap = this.catalog.snapshot;
    const card: CapabilityCard =
      snap?.byName.get(toolName) ??
      buildCapabilityCard({
        kind: toolName.startsWith("mcp__") ? "mcp" : "skill",
        name: toolName,
        server,
        description,
      }, -1);
    if (!isActionRiskAllowed(card.actionMask, card.objectMaskLo, card.objectMaskHi, card.serverId, card.risk, scope)) {
      return { allowed: false, reason: `Tool ${toolName} is prohibited by active user constraints` };
    }
    return { allowed: true };
  }

  registerTool(scope: Context): (() => void) | undefined {
    if (this.mode === "off" || this.mode === "shadow") return undefined;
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
      const record = this.recordDiscovery(callId, 0, formatted.output, formatted.serialized);
      return { ...formatted, record };
    }

    const input = validateToolSearchInput(rawArgs);
    const isRetry = this.inputSearchCallIds.has(callId);
    if (!isRetry && this.inputSearchCallIds.size >= MAX_SEARCHES_PER_INPUT) {
      const formatted = formatToolSearchOutput("partial", [], input.limit);
      const record = this.recordDiscovery(callId, snap.generation, formatted.output, formatted.serialized);
      return { ...formatted, record };
    }
    this.inputSearchCallIds.add(callId);

    const local = snap.searchLocal(input.query, {
      kind: input.kind,
      server: input.server,
      limit: input.limit,
      signal,
      userConstraintScope: this.activeUserScope,
    });

    const pool =
      snap.indexC && local.scope.kind === "allow" && local.status === "hit"
        ? snap.indexC.retrievePool(snap.indexB, local.scope, 30).rrfTop30
        : local.hits;

    const decided = await this.decisionRanker.resolve(local, pool, input.limit, {
      signal,
      generation: snap.generation,
      currentGeneration: () => this.catalog.generation,
      isAuthorized: card => this.catalog.snapshot?.validNames.has(card.name) ?? false,
    });

    const planNames = this.frozenPlan ? new Set(this.frozenPlan.orderedNames) : undefined;
    const candidateItems = decided.hits
      .filter(hit => {
        if (hit.card.kind === "mcp" && planNames && !planNames.has(hit.card.name)) return false;
        return true;
      })
      .map(hit => ({
        kind: hit.card.kind,
        name: hit.card.name,
        summary: hit.card.description,
      }));

    let status = decided.status;
    if (!snap.complete && (status === "hit" || status === "none")) {
      status = "partial";
    }
    if (decided.hits.length > candidateItems.length && status === "hit") {
      status = "partial";
    }

    const formatted = formatToolSearchOutput(status, candidateItems, input.limit, snap.validNames);
    const record = this.recordDiscovery(callId, snap.generation, formatted.output, formatted.serialized);
    return { ...formatted, record };
  }

  prepareProjection(options: GenerateOptions, route: AiSdkRoute): PromptProjection | undefined {
    if (this.mode === "off" || this.collisionDisabled || options.purpose === "compaction") {
      return undefined;
    }
    const routeFingerprint = `${route.replayFormat}:${options.model}`;
    const systemText = [
      ...(options.system ? [options.system] : []),
      ...options.messages
        .filter(m => m.role === "system")
        .flatMap(m => m.content.filter(b => b.type === "text").map(b => b.text)),
    ].join("\n\n");
    const systemDigest = sha256Hex(systemText);

    if (!this.frozenPlan) {
      this.frozenPlan = buildFrozenPlan(
        {
          planId: `${this.scope.sessionId}:${this.scope.ownerThreadId}:v1`,
          mode: this.mode,
          wireVersion: 1,
          owner: this.scope.ownerThreadId,
          replayFormat: route.replayFormat,
          routeFingerprint,
          systemDigest,
          searchToolName: this.searchToolName,
          pinnedTools: this.pinnedTools,
        },
        options.tools ?? [],
      );
    }

    const compat = verifyPlanCompatibility(this.frozenPlan, routeFingerprint, systemDigest);
    if (!compat.compatible && this.mode !== "shadow") {
      this.frozenPlan = buildFrozenPlan(
        {
          planId: `${this.scope.sessionId}:${this.scope.ownerThreadId}:${Date.now()}`,
          mode: this.mode,
          wireVersion: 1,
          owner: this.scope.ownerThreadId,
          replayFormat: route.replayFormat,
          routeFingerprint,
          systemDigest,
          searchToolName: this.searchToolName,
          pinnedTools: this.pinnedTools,
        },
        options.tools ?? [],
      );
    }

    if (this.mode === "shadow") {
      return undefined;
    }

    const plan = this.frozenPlan;
    const toolResultOverrides = new Map<string, readonly { readonly type: "tool-reference"; readonly toolName: string }[]>();
    if (plan.mode === "messages_references" && route.replayFormat === "oma-messages-v1") {
      for (const [callId, discovery] of this.trustedDiscoveries.entries()) {
        if (discovery.planId !== plan.planId || discovery.expandedMcpRefs.length === 0) continue;
        const refs = discovery.expandedMcpRefs
          .filter(name => plan.deferredNames.has(name))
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
      toolResultOverrides: toolResultOverrides.size > 0 ? toolResultOverrides : undefined,
      onWireBody: (rawBody: string) => {
        this.tracker.record(rawBody, routeFingerprint, plan.systemCacheControl ? "ephemeral" : "none");
      },
    };
  }

  renderCompactSkillCatalog(maxBytes = 2048): string {
    const snap = this.catalog.snapshot;
    if (!snap) return "";
    const skills = snap.cards.filter(card => card.kind === "skill" && card.enabled && card.modelInvocable);
    const pinned = skills.filter(card => card.pinned || this.pinnedTools.has(card.name));
    const lines = [
      `Available skills (${skills.length} total). Use ${this.searchToolName} to discover skills by intent, then load any exact skill name with the skill tool.`,
    ];
    for (const card of pinned) {
      const candidate = `- ${card.name}: ${card.description.slice(0, 120)}`;
      const next = [...lines, candidate].join("\n");
      if (Buffer.byteLength(next, "utf8") > maxBytes) break;
      lines.push(candidate);
    }
    return lines.join("\n");
  }

  dispose(): void {
    this.catalog.invalidate();
    this.trustedDiscoveries.clear();
    this.expandedMcpNames.clear();
    this.clearUserInput();
    this.frozenPlan = undefined;
    this.registeredToolRef = undefined;
  }

  private recordDiscovery(
    callId: string,
    generation: number,
    output: ToolSearchOutput,
    serialized: string,
  ): DiscoveryRecord {
    const existing = this.trustedDiscoveries.get(callId);
    if (existing) return existing;
    const planId = this.frozenPlan?.planId ?? `${this.scope.sessionId}:${this.scope.ownerThreadId}:v1`;
    const expandedMcpRefs: string[] = [];
    if (this.frozenPlan && this.frozenPlan.mode === "messages_references") {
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
    this.onDiscovery?.(record);
    return record;
  }
}
