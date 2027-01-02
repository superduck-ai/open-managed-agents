import type { Context } from "@deepseek-ai/cordis";
import type { GenerateOptions } from "@deepseek-ai/dsh-llm";
import type { AiSdkRoute, PromptProjection } from "../llm-ai-sdk/route.ts";
import { buildCapabilityCard, sha256Hex, type CapabilitySource } from "./cards.ts";
import { extractConstraintScope, isActionRiskAllowed, type ConstraintOutcome } from "./constraints.ts";
import {
  formatToolSearchOutput, MAX_SEARCHES_PER_INPUT, TOOL_SEARCH_DESCRIPTION,
  TOOL_SEARCH_INPUT_SCHEMA, TOOL_SEARCH_NAME, validateToolSearchInput,
  type ToolSearchMode, type ToolSearchOutput,
} from "./contracts.ts";
import { buildFrozenPlan, type FrozenPlan } from "./projection.ts";
import { CatalogSnapshot } from "./rank-b.ts";

export interface DiscoveryRecord {
  readonly callId: string;
  readonly planId: string;
  readonly expandedMcpRefs: readonly string[];
}

export interface ToolSearchControllerOptions {
  readonly mode: ToolSearchMode;
  readonly scope: { readonly sessionId: string; readonly ownerThreadId: string };
  readonly searchToolName?: string;
  readonly pinnedTools?: ReadonlySet<string>;
}

function parseMcpToolName(toolName: string): { server: string; bareName: string } | undefined {
  if (!toolName.startsWith("mcp__")) return undefined;
  const sep = toolName.indexOf("__", 5);
  return sep > 5 && sep + 2 < toolName.length ? { server: toolName.slice(5, sep), bareName: toolName.slice(sep + 2) } : undefined;
}

export class ToolSearchController {
  readonly mode: ToolSearchMode;
  readonly searchToolName: string;
  private readonly scope: { readonly sessionId: string; readonly ownerThreadId: string };
  private readonly pinnedTools: ReadonlySet<string>;
  private currentSnapshot?: CatalogSnapshot;
  private latestGeneration = 0;
  private frozenPlan?: FrozenPlan;
  private registeredToolRef?: object;
  private collisionDisabled = false;
  private activeUserScope?: ConstraintOutcome;
  private readonly inputSearchCallIds = new Set<string>();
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
    const nextGen = this.latestGeneration + 1;
    const next = new CatalogSnapshot(nextGen, sources, complete);
    if (this.currentSnapshot?.catalogDigest === next.catalogDigest && this.currentSnapshot.complete === next.complete) return this.currentSnapshot;
    this.latestGeneration = nextGen;
    return (this.currentSnapshot = next);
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
    if (scope.kind !== "allow") {
      return { allowed: false, reason: `Tool execution ${scope.kind === "none" ? "blocked by user constraint" : "requires clarification"} (${scope.reason})` };
    }
    if (scope.denied.length === 0 && !scope.denyAllWrites) return { allowed: true };
    const parsedMcp = parseMcpToolName(toolName);
    const card = this.currentSnapshot?.byName.get(toolName) ?? buildCapabilityCard({
      kind: parsedMcp ? "mcp" : "skill",
      name: toolName,
      bareName: parsedMcp?.bareName ?? toolName,
      server: server || parsedMcp?.server || "",
      description,
    }, -1);
    return isActionRiskAllowed(card, scope) ? { allowed: true } : { allowed: false, reason: `Tool ${toolName} is prohibited by active user constraints` };
  }

  registerTool(scope: Context): (() => void) | undefined {
    if (this.mode === "off") return undefined;
    if (scope.tools.get(this.searchToolName)) { this.collisionDisabled = true; return undefined; }
    const definition = {
      name: this.searchToolName,
      description: TOOL_SEARCH_DESCRIPTION,
      parameters: TOOL_SEARCH_INPUT_SCHEMA as unknown as Record<string, unknown>,
      output: { schema: { type: "string" as const }, render: (_args: unknown, value: unknown) => [{ type: "text" as const, text: String(value) }] },
      isConcurrencySafe: () => true,
      execute: async (args: unknown, exec: { callId: string; signal: AbortSignal }) => (await this.executeSearch(exec.callId, args, exec.signal)).serialized,
    };
    this.registeredToolRef = definition;
    const dispose = scope.tools.register(definition);
    return () => { this.registeredToolRef = undefined; dispose(); };
  }

  async executeSearch(callId: string, rawArgs: unknown, signal?: AbortSignal): Promise<{ output: ToolSearchOutput; serialized: string; record: DiscoveryRecord }> {
    const snap = this.currentSnapshot;
    if (!snap) {
      const formatted = formatToolSearchOutput("unavailable", [], 5);
      return { ...formatted, record: this.recordDiscovery(callId, formatted.output) };
    }
    const input = validateToolSearchInput(rawArgs);
    if (!this.inputSearchCallIds.has(callId) && this.inputSearchCallIds.size >= MAX_SEARCHES_PER_INPUT) {
      const formatted = formatToolSearchOutput("partial", [], input.limit);
      return { ...formatted, record: this.recordDiscovery(callId, formatted.output) };
    }
    this.inputSearchCallIds.add(callId);
    const local = snap.searchLocal(input.query, { kind: input.kind, server: input.server, limit: input.limit, signal, userConstraintScope: this.activeUserScope });
    const planNames = this.frozenPlan ? new Set(this.frozenPlan.orderedNames) : undefined;
    const items = local.hits
      .filter(hit => hit.card.kind !== "mcp" || !planNames || planNames.has(hit.card.name))
      .map(hit => ({ kind: hit.card.kind, name: hit.card.name, summary: hit.card.description }));
    const status = (!snap.complete && (local.status === "hit" || local.status === "none")) || (local.hits.length > items.length && local.status === "hit") ? "partial" : local.status;
    const formatted = formatToolSearchOutput(status, items, input.limit, snap.validNames);
    return { ...formatted, record: this.recordDiscovery(callId, formatted.output) };
  }

  prepareProjection(options: GenerateOptions, route: AiSdkRoute): PromptProjection | undefined {
    if (this.mode === "off" || this.collisionDisabled || options.purpose === "compaction") return undefined;
    const routeFingerprint = `${route.replayFormat}:${options.model}`;
    const systemDigest = sha256Hex([
      ...(options.system ? [options.system] : []),
      ...options.messages.filter(m => m.role === "system").flatMap(m => m.content.filter(b => b.type === "text").map(b => b.text)),
    ].join("\n\n"));

    if (!this.frozenPlan || this.frozenPlan.routeFingerprint !== routeFingerprint || this.frozenPlan.stableSystemDigest !== systemDigest) {
      this.expandedMcpNames.clear();
      this.frozenPlan = buildFrozenPlan({
        planId: `${this.scope.sessionId}:${this.scope.ownerThreadId}:${this.frozenPlan ? Date.now() : "v1"}`,
        mode: this.mode, replayFormat: route.replayFormat, routeFingerprint, systemDigest, searchToolName: this.searchToolName, pinnedTools: this.pinnedTools,
      }, options.tools ?? []);
    }

    const plan = this.frozenPlan;
    const validNames = this.currentSnapshot?.validNames;
    const toolResultOverrides = new Map<string, readonly { readonly type: "tool-reference"; readonly toolName: string }[]>();
    if (plan.mode === "messages_references" && route.replayFormat === "oma-messages-v1") {
      for (const [callId, discovery] of this.trustedDiscoveries) {
        if (discovery.planId !== plan.planId || discovery.expandedMcpRefs.length === 0) continue;
        const refs = discovery.expandedMcpRefs
          .filter(name => plan.deferredNames.has(name) && (!validNames || validNames.has(name)))
          .map(toolName => ({ type: "tool-reference" as const, toolName }));
        if (refs.length > 0) toolResultOverrides.set(callId, refs);
      }
    }
    return {
      tools: plan.tools,
      systemCacheControl: plan.systemCacheControl,
      searchToolName: this.searchToolName,
      toolResultOverrides: toolResultOverrides.size > 0 ? toolResultOverrides : undefined,
    };
  }

  dispose(): void {
    this.latestGeneration++;
    this.currentSnapshot = this.activeUserScope = this.frozenPlan = this.registeredToolRef = undefined;
    this.trustedDiscoveries.clear();
    this.expandedMcpNames.clear();
    this.inputSearchCallIds.clear();
  }

  private recordDiscovery(callId: string, output: ToolSearchOutput): DiscoveryRecord {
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
    const record: DiscoveryRecord = { callId, planId, expandedMcpRefs };
    this.trustedDiscoveries.set(callId, record);
    return record;
  }
}
