import { expect, test } from "bun:test";
import { ConfigurationError, readToolSearchMode } from "../src/config.ts";
import { ExternalMcpClient } from "../src/external-mcp/client.ts";
import { formatToolSearchOutput, ToolSearchController, ToolSearchValidationError, validateToolSearchInput } from "../src/tool-search/index.ts";

test("tool_search input, output, and mode config contracts enforce strict boundaries", () => {
  expect(readToolSearchMode({})).toBe("off");
  expect(readToolSearchMode({ OMA_BRAIN_TOOL_SEARCH_MODE: "messages_references" })).toBe("messages_references");
  expect(() => readToolSearchMode({ OMA_BRAIN_TOOL_SEARCH_MODE: "invalid_mode" })).toThrow(ConfigurationError);

  expect(validateToolSearchInput({ query: "  find ticket  " })).toEqual({ query: "find ticket", limit: 5 });
  expect(validateToolSearchInput({ query: "查工单", kind: "mcp", server: "jira", limit: 10 })).toEqual({ query: "查工单", kind: "mcp", server: "jira", limit: 10 });
  for (const invalid of [
    { query: "   " }, { query: "a\u0000b" }, { query: "x".repeat(501) },
    { query: "ok", kind: "skill", server: "jira" }, { query: "ok", extra: 1 }, { query: "ok", limit: 11 },
  ]) {
    expect(() => validateToolSearchInput(invalid)).toThrow(ToolSearchValidationError);
  }

  const formatted = formatToolSearchOutput(
    "hit",
    [
      { kind: "mcp", name: "mcp__jira__get_ticket", summary: "Get\n\t ticket" },
      { kind: "mcp", name: "mcp__jira__get_ticket", summary: "Duplicate" },
      { kind: "skill", name: "unauthorized-skill", summary: "Hidden" },
    ],
    5,
    new Set(["mcp__jira__get_ticket", "search-order"]),
  );
  expect(formatted.output).toEqual({ status: "hit", items: [{ kind: "mcp", name: "mcp__jira__get_ticket", summary: "Get ticket" }] });
});

test("ToolSearchController enforces quota, user constraint override (with and without snapshot), and child thread isolation", async () => {
  const makeController = (ownerThreadId: string) => new ToolSearchController({ mode: "compact_skills", scope: { sessionId: "s1", ownerThreadId } });

  const uncataloged = makeController("parent");
  uncataloged.bindUserInput("in_0", "Do not update Jira tickets, update Zendesk tickets instead.");
  expect(uncataloged.checkExecutionAllowed("mcp__jira__update_ticket").allowed).toBe(false);
  expect(uncataloged.checkExecutionAllowed("mcp__zendesk__update_ticket").allowed).toBe(true);

  const parent = makeController("parent");
  parent.updateCatalog([
    { kind: "skill", name: "delete-file", bareName: "delete-file", description: "Delete files" },
    { kind: "skill", name: "search-file", bareName: "search-file", description: "Search files" },
  ]);
  parent.bindUserInput("in_1", "不要删除文件，只帮我查找文件");
  expect((await parent.executeSearch("c1", { query: "delete-file 删除文件" })).output.items.some(i => i.name === "delete-file")).toBe(false);
  expect(parent.checkExecutionAllowed("delete-file").allowed).toBe(false);
  expect(parent.checkExecutionAllowed("search-file").allowed).toBe(true);

  expect((await parent.executeSearch("c1", { query: "查找文件" })).record.callId).toBe("c1");
  await parent.executeSearch("c2", { query: "查找文件" });
  expect((await parent.executeSearch("c3", { query: "查找文件" })).output).toEqual({ status: "partial", items: [] });

  const child = makeController("child_1");
  child.updateCatalog([{ kind: "skill", name: "audit-report", bareName: "audit-report", description: "Audit report" }]);
  expect((await child.executeSearch("cc1", { query: "查找文件" })).output.items.some(i => i.name === "search-file")).toBe(false);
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
        return reply({ protocolVersion: "2025-11-25", capabilities: mode === "no_tools" ? {} : { tools: {} }, serverInfo: { name: "paged", version: "1" } });
      }
      if (body.method.startsWith("notifications/")) return new Response(null, { status: 202 });
      if (body.method !== "tools/list") return new Response(null, { status: 404 });
      if (mode === "overflow") {
        return reply({ tools: Array.from({ length: 3005 }, (_, i) => ({ name: `tool_${i}`, description: `Tool ${i}`, inputSchema: { type: "object", properties: {} } })) });
      }
      const cursor = body.params?.cursor;
      if (!cursor) return reply({ tools: [{ name: "tool_page_1", description: "Page 1", inputSchema: { type: "object", properties: {} } }], nextCursor: "cursor_2" });
      if (cursor === "cursor_2") {
        return reply({ tools: [{ name: "tool_page_2", description: "Page 2", inputSchema: { type: "object", properties: {} } }], ...(mode === "cycle" ? { nextCursor: "cursor_2" } : {}) });
      }
      return new Response(null, { status: 404 });
    },
  });

  const runWith = async <T>(nextMode: typeof mode, fn: (client: ExternalMcpClient) => Promise<T>): Promise<T> => {
    mode = nextMode;
    const client = new ExternalMcpClient({ name: "paged", prefix: "paged", type: "http", url: server.url, headers: {}, disabledTools: new Set(), interactiveOAuth: false });
    try { return await fn(client); } finally { await client.close(); }
  };

  try {
    await runWith("paged", async c => {
      expect((await c.discover(new AbortController().signal)).map(t => t.name)).toEqual(["mcp__paged__tool_page_1", "mcp__paged__tool_page_2"]);
      expect(c.discoveryPartial).toBe(false);
    });
    await runWith("no_tools", async c => {
      expect(await c.discover(new AbortController().signal)).toEqual([]);
      expect(c.discoveryPartial).toBe(false);
    });
    await runWith("overflow", async c => {
      expect(await c.discover(new AbortController().signal)).toHaveLength(3000);
      expect(c.discoveryPartial).toBe(true);
    });
    await runWith("cycle", async c => {
      await expect(c.discover(new AbortController().signal)).rejects.toThrow("Duplicate MCP tools/list pagination cursor");
    });
  } finally {
    server.stop(true);
  }
});
