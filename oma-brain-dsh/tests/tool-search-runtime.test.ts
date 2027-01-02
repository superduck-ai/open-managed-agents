import { expect, test } from "bun:test";
import { ConfigurationError, readToolSearchMode } from "../src/config.ts";
import { ExternalMcpClient } from "../src/external-mcp/client.ts";
import {
  formatToolSearchOutput,
  ToolSearchController,
  ToolSearchValidationError,
  validateToolSearchInput,
} from "../src/tool-search/index.ts";

test("tool_search input, output, and mode config contracts enforce strict boundaries", () => {
  expect(readToolSearchMode({})).toBe("off");
  expect(readToolSearchMode({ OMA_BRAIN_TOOL_SEARCH_MODE: "messages_references" })).toBe("messages_references");
  expect(() => readToolSearchMode({ OMA_BRAIN_TOOL_SEARCH_MODE: "invalid_mode" })).toThrow(ConfigurationError);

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

test("ToolSearchController enforces quota, user constraint override (with and without snapshot), and child thread isolation", async () => {
  const uncataloged = new ToolSearchController({
    mode: "compact_skills",
    scope: { scopeId: "ws1", sessionId: "s1", ownerThreadId: "parent", agentId: "root", grantRevision: "g1" },
  });
  uncataloged.bindUserInput("in_0", "Do not update Jira tickets, update Zendesk tickets instead.");
  expect(uncataloged.checkExecutionAllowed("mcp__jira__update_ticket").allowed).toBe(false);
  expect(uncataloged.checkExecutionAllowed("mcp__zendesk__update_ticket").allowed).toBe(true);

  const parent = new ToolSearchController({
    mode: "compact_skills",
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
    scope: { scopeId: "ws1", sessionId: "s1", ownerThreadId: "child_1", agentId: "reviewer", grantRevision: "g1" },
  });
  child.updateCatalog([
    { kind: "skill", name: "audit-report", bareName: "audit-report", description: "Audit report" },
  ]);
  const childRes = await child.executeSearch("cc1", { query: "查找文件" });
  expect(childRes.output.items.some(item => item.name === "search-file")).toBe(false);
});

test("ExternalMcpClient follows nextCursor, rejects cursor cycles, and handles servers without tools capability", async () => {
  let mode: "paged" | "cycle" | "no_tools" | "overflow" = "paged";
  const server = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(request) {
      if (request.method !== "POST") return new Response(null, { status: 405 });
      const body = (await request.json()) as { id?: number; method: string; params?: { cursor?: string } };
      const reply = (result: unknown) => Response.json({ jsonrpc: "2.0", id: body.id, result });
      if (body.method === "initialize") {
        return reply({
          protocolVersion: "2025-11-25",
          capabilities: mode === "no_tools" ? {} : { tools: {} },
          serverInfo: { name: "paged", version: "1" },
        });
      }
      if (body.method.startsWith("notifications/")) return new Response(null, { status: 202 });
      if (body.method === "tools/list") {
        if (mode === "overflow") {
          return reply({
            tools: Array.from({ length: 3005 }, (_, i) => ({
              name: `tool_${i}`,
              description: `Tool ${i}`,
              inputSchema: { type: "object", properties: {} },
            })),
          });
        }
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
            ...(mode === "cycle" ? { nextCursor: "cursor_2" } : {}),
          });
        }
      }
      return new Response(null, { status: 404 });
    },
  });

  const makeClient = () =>
    new ExternalMcpClient({
      name: "paged",
      prefix: "paged",
      type: "http",
      url: server.url,
      headers: {},
      disabledTools: new Set(),
      interactiveOAuth: false,
    });

  try {
    const paged = makeClient();
    const tools = await paged.discover(new AbortController().signal);
    expect(tools.map(t => t.name)).toEqual(["mcp__paged__tool_page_1", "mcp__paged__tool_page_2"]);
    expect(paged.discoveryPartial).toBe(false);
    await paged.close();

    mode = "no_tools";
    const noTools = makeClient();
    expect(await noTools.discover(new AbortController().signal)).toEqual([]);
    expect(noTools.discoveryPartial).toBe(false);
    await noTools.close();

    mode = "overflow";
    const overflow = makeClient();
    const capped = await overflow.discover(new AbortController().signal);
    expect(capped).toHaveLength(3000);
    expect(overflow.discoveryPartial).toBe(true);
    await overflow.close();

    mode = "cycle";
    const looping = makeClient();
    await expect(looping.discover(new AbortController().signal)).rejects.toThrow("Duplicate MCP tools/list pagination cursor");
    await looping.close();
  } finally {
    server.stop(true);
  }
});
