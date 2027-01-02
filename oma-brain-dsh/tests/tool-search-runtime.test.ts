import { expect, test } from "bun:test";
import { ExternalMcpClient } from "../src/external-mcp/client.ts";
import {
  CatalogSnapshot,
  formatToolSearchOutput,
  GuardedDecisionRanker,
  ToolSearchController,
  ToolSearchValidationError,
  validateToolSearchInput,
  type DecisionRanker,
  type Verdict,
} from "../src/tool-search/index.ts";

test("tool_search input and output contracts enforce strict Draft-07 boundaries", () => {
  expect(validateToolSearchInput({ query: "  find ticket  " })).toEqual({ query: "find ticket", limit: 5 });
  expect(validateToolSearchInput({ query: "查工单", kind: "mcp", server: "jira", limit: 10 })).toEqual({
    query: "查工单",
    kind: "mcp",
    server: "jira",
    limit: 10,
  });

  expect(() => validateToolSearchInput({ query: "   " })).toThrow(ToolSearchValidationError);
  expect(() => validateToolSearchInput({ query: "a\u0000b" })).toThrow(ToolSearchValidationError);
  expect(() => validateToolSearchInput({ query: "x".repeat(501) })).toThrow(ToolSearchValidationError);
  expect(() => validateToolSearchInput({ query: "ok", kind: "skill", server: "jira" })).toThrow(ToolSearchValidationError);
  expect(() => validateToolSearchInput({ query: "ok", extra: 1 })).toThrow(ToolSearchValidationError);
  expect(() => validateToolSearchInput({ query: "ok", limit: 11 })).toThrow(ToolSearchValidationError);

  const validNames = new Set(["mcp__jira__get_ticket", "search-order"]);
  const formatted = formatToolSearchOutput(
    "hit",
    [
      { kind: "mcp", name: "mcp__jira__get_ticket", summary: "Get\n\t ticket" },
      { kind: "mcp", name: "mcp__jira__get_ticket", summary: "Duplicate" },
      { kind: "skill", name: "unauthorized-skill", summary: "Hidden" },
    ],
    5,
    validNames,
  );
  expect(formatted.output.status).toBe("hit");
  expect(formatted.output.items).toEqual([{ kind: "mcp", name: "mcp__jira__get_ticket", summary: "Get ticket" }]);
});

test("GuardedDecisionRanker enforces 150ms deadline, shadow non-blocking, circuit breaker, and verdict validation", async () => {
  const snap = new CatalogSnapshot(1, "ranker-scope", [
    { kind: "mcp", name: "mcp__jira__get_ticket", bareName: "get_ticket", server: "jira", description: "Get Jira ticket" },
    { kind: "mcp", name: "mcp__jira__search_ticket", bareName: "search_ticket", server: "jira", description: "Search Jira tickets" },
  ]);
  const local = snap.searchLocal("jira ticket", { limit: 5 });

  let slowAborted = false;
  const slowRanker: DecisionRanker = {
    version: "slow-v1",
    rank: (_input, signal) =>
      new Promise<Verdict>((resolve, reject) => {
        signal.addEventListener("abort", () => {
          slowAborted = true;
          reject(new Error("aborted"));
        });
        setTimeout(() => resolve({ kind: "rank", ids: [1, 0] }), 400);
      }),
  };

  const deadlineGuard = new GuardedDecisionRanker(slowRanker, {
    mode: "rerank",
    totalDeadlineMs: 40,
    cancelSlowPathMs: 25,
    marginThreshold: 50,
  });
  const timedOut = await deadlineGuard.resolve(local, local.hits, 5);
  expect(timedOut.source).toBe("fallback_b");
  expect(timedOut.status).toBe("hit");
  expect(timedOut.hits.length).toBe(local.hits.length);
  expect(slowAborted).toBe(true);

  const shadowLogs: string[] = [];
  const shadowGuard = new GuardedDecisionRanker(
    {
      version: "shadow-v1",
      rank: async () => {
        await new Promise(r => setTimeout(r, 20));
        return { kind: "rank", ids: [0] };
      },
    },
    {
      mode: "shadow",
      onShadowComparison: rec => shadowLogs.push(rec.verdictKind),
    },
  );
  const t0 = Bun.nanoseconds();
  const shadowRes = await shadowGuard.resolve(local, local.hits, 5);
  expect((Bun.nanoseconds() - t0) / 1e6).toBeLessThan(10);
  expect(shadowRes.source).toBe("local_b");
  await new Promise(r => setTimeout(r, 35));
  expect(shadowLogs).toEqual(["rank"]);

  let nowMs = 1_000;
  let shouldFail = true;
  const flakyRanker: DecisionRanker = {
    version: "flaky-v1",
    rank: async () => {
      if (shouldFail) throw new Error("upstream_500");
      return { kind: "rank", ids: [0] };
    },
  };
  const breakerGuard = new GuardedDecisionRanker(flakyRanker, {
    mode: "rerank",
    marginThreshold: 50,
    breakerFailureThreshold: 3,
    breakerWindowMs: 30_000,
    breakerCooldownMs: 60_000,
    now: () => nowMs,
  });
  for (let i = 0; i < 3; i++) {
    const res = await breakerGuard.resolve(local, local.hits, 5);
    expect(res.source).toBe("fallback_b");
  }
  expect(breakerGuard.circuitState).toBe("open");
  const openRes = await breakerGuard.resolve(local, local.hits, 5);
  expect(openRes.fallbackReason).toBe("circuit_open");

  nowMs += 61_000;
  expect(breakerGuard.circuitState).toBe("half_open");
  shouldFail = false;
  const recovered = await breakerGuard.resolve(local, local.hits, 5);
  expect(recovered.source).toBe("decision_ranker");
  expect(breakerGuard.circuitState).toBe("closed");

  const badVerdictRanker: DecisionRanker = {
    version: "bad-v1",
    rank: async () => ({ kind: "rank", ids: [0, 0, 99] }),
  };
  const badGuard = new GuardedDecisionRanker(badVerdictRanker, { mode: "rerank", marginThreshold: 50 });
  const badFallback = await badGuard.resolve(local, local.hits, 5);
  expect(badFallback.source).toBe("fallback_b");
  expect(badFallback.fallbackReason).toBe("duplicate_candidate_id");
});

test("ToolSearchController enforces quota, user constraint override, and child thread isolation", async () => {
  const parent = new ToolSearchController({
    mode: "compact_skills",
    forceEnable: true,
    scope: { scopeId: "ws1", sessionId: "s1", ownerThreadId: "parent", agentId: "root", grantRevision: "g1" },
  });
  parent.updateCatalog([
    { kind: "skill", name: "delete-file", bareName: "delete-file", description: "Delete files" },
    { kind: "skill", name: "search-file", bareName: "search-file", description: "Search files" },
  ]);

  parent.bindUserInput("in_1", "不要删除文件，只帮我查找文件");
  const rewriteAttempt = await parent.executeSearch("c1", { query: "delete-file 删除文件" });
  expect(rewriteAttempt.output.items.some(item => item.name === "delete-file")).toBe(false);
  expect(parent.checkExecutionAllowed("delete-file").allowed).toBe(false);
  expect(parent.checkExecutionAllowed("search-file").allowed).toBe(true);

  const retrySameCall = await parent.executeSearch("c1", { query: "查找文件" });
  expect(retrySameCall.record.callId).toBe("c1");
  await parent.executeSearch("c2", { query: "查找文件" });
  const thirdCall = await parent.executeSearch("c3", { query: "查找文件" });
  expect(thirdCall.output.status).toBe("partial");
  expect(thirdCall.output.items).toHaveLength(0);

  const child = new ToolSearchController({
    mode: "compact_skills",
    forceEnable: true,
    scope: { scopeId: "ws1", sessionId: "s1", ownerThreadId: "child_1", agentId: "reviewer", grantRevision: "g1" },
  });
  child.updateCatalog([
    { kind: "skill", name: "audit-report", bareName: "audit-report", description: "Audit report" },
  ]);
  const childRes = await child.executeSearch("cc1", { query: "查找文件" });
  expect(childRes.output.items.some(item => item.name === "search-file")).toBe(false);
});

test("ExternalMcpClient follows nextCursor across pages and rejects cursor cycles", async () => {
  let cycleMode = false;
  const server = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(request) {
      if (request.method !== "POST") return new Response(null, { status: 405 });
      const body = (await request.json()) as { id?: number; method: string; params?: { cursor?: string } };
      const reply = (result: unknown) => Response.json({ jsonrpc: "2.0", id: body.id, result });
      if (body.method === "initialize") {
        return reply({ protocolVersion: "2025-11-25", capabilities: { tools: {} }, serverInfo: { name: "paged", version: "1" } });
      }
      if (body.method.startsWith("notifications/")) return new Response(null, { status: 202 });
      if (body.method === "tools/list") {
        const cursor = body.params?.cursor;
        if (!cursor) {
          return reply({
            tools: [{ name: "tool_page_1", description: "Page 1", inputSchema: { type: "object", properties: {} } }],
            nextCursor: "cursor_2",
          });
        }
        if (cursor === "cursor_2") {
          return reply({
            tools: [{ name: "tool_page_2", description: "Page 2", inputSchema: { type: "object", properties: {} } }],
            ...(cycleMode ? { nextCursor: "cursor_2" } : {}),
          });
        }
      }
      return new Response(null, { status: 404 });
    },
  });

  try {
    const client = new ExternalMcpClient({
      name: "paged",
      prefix: "paged",
      type: "http",
      url: server.url,
      headers: {},
      disabledTools: new Set(),
      interactiveOAuth: false,
    });
    const tools = await client.discover(new AbortController().signal);
    expect(tools.map(t => t.name)).toEqual(["mcp__paged__tool_page_1", "mcp__paged__tool_page_2"]);
    expect(client.discoveryPartial).toBe(false);
    await client.close();

    cycleMode = true;
    const loopingClient = new ExternalMcpClient({
      name: "paged",
      prefix: "paged",
      type: "http",
      url: server.url,
      headers: {},
      disabledTools: new Set(),
      interactiveOAuth: false,
    });
    await expect(loopingClient.discover(new AbortController().signal)).rejects.toThrow("Duplicate MCP tools/list pagination cursor");
    await loopingClient.close();
  } finally {
    server.stop(true);
  }
});
