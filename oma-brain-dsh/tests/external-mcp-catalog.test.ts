import { expect, test } from "bun:test";
import { Context } from "@deepseek-ai/cordis";
import { PermanentAdmissionError } from "../src/claim.ts";
import {
  InvalidExternalMcpCatalogError,
  MAX_EXTERNAL_MCP_DESCRIPTION_BYTES,
  MAX_EXTERNAL_MCP_FULL_TOOL_NAME_BYTES,
  MAX_EXTERNAL_MCP_SCHEMA_BYTES,
  MAX_EXTERNAL_MCP_SCHEMA_DEPTH,
  MAX_EXTERNAL_MCP_TOOLS_PER_SERVER,
  validateExternalMcpCatalog,
} from "../src/external-mcp/catalog.ts";
import { ExternalMcpClient } from "../src/external-mcp/client.ts";
import { externalServers } from "../src/external-mcp/config.ts";
import { createOmaSession } from "../src/oma-session.ts";
import { mountOma } from "../src/plugin.ts";
import { OmaApi } from "../src/api.ts";
import { registerWorkerTask } from "../src/worker-registration.ts";
import { Backend, textEvents, toolEvents } from "./backend.ts";
import type { Payload } from "../src/json.ts";

function nestedObjectSchema(depth: number): Record<string, unknown> {
  let node: Record<string, unknown> = { type: "string" };
  for (let i = 0; i < depth; i += 1) {
    node = { type: "object", properties: { next: node } };
  }
  return { type: "object", properties: { root: node } };
}

function mcpServer(
  listTools: (callCount: number) => unknown,
  options: {
    sessionId?: string;
    expireFirstCall?: boolean;
    onToolCall?: (name: string) => unknown;
  } = {},
) {
  let listCount = 0;
  let callCount = 0;
  let currentSession = options.sessionId;
  const server = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(request) {
      if (request.method !== "POST") return new Response(null, { status: 405 });
      const body = (await request.json()) as Payload;
      if (body.method.startsWith("notifications/")) return new Response(null, { status: 202 });
      if (body.method === "server/discover") return new Response(null, { status: 404 });
      const headers: Record<string, string> = { "Content-Type": "application/json" };
      if (currentSession) headers["Mcp-Session-Id"] = currentSession;
      if (body.method === "initialize") {
        if (options.expireFirstCall && listCount > 0) currentSession = `${options.sessionId ?? "sess"}-2`;
        if (currentSession) headers["Mcp-Session-Id"] = currentSession;
        return new Response(JSON.stringify({
          jsonrpc: "2.0",
          id: body.id,
          result: { protocolVersion: "2024-11-05", capabilities: { tools: {} }, serverInfo: { name: "test", version: "1" } },
        }), { headers });
      }
      if (body.method === "tools/list") {
        listCount += 1;
        return new Response(JSON.stringify({
          jsonrpc: "2.0",
          id: body.id,
          result: { tools: listTools(listCount) },
        }), { headers });
      }
      if (body.method === "tools/call") {
        callCount += 1;
        if (options.expireFirstCall && callCount === 1) {
          return new Response("session expired", { status: 404 });
        }
        const content = options.onToolCall ? options.onToolCall(body.params.name) : [{ type: "text", text: "ok" }];
        return new Response(JSON.stringify({
          jsonrpc: "2.0",
          id: body.id,
          result: { content },
        }), { headers });
      }
      return new Response(null, { status: 404 });
    },
  });
  return {
    url: server.url.href,
    get listCount() { return listCount; },
    get callCount() { return callCount; },
    close: () => server.stop(true),
  };
}

async function createSessionFixture(mcpServers: Payload) {
  const b = new Backend();
  await b.ready;
  const route = b.route.bind(b);
  b.route = async (request) =>
    new URL(request.url).pathname === `/v2/sessions/${b.a.session_id}`
      ? Response.json({
          session_context: {
            cwd: "/workspace",
            model: "test-model",
            runtime_tools: [],
            subagents: b.a.launch.subagents,
            mcp_config: { mcpServers },
          },
        })
      : route(request);
  const ctx = new Context();
  const api = new OmaApi(b.url, (async (input, init) => {
    const request = new Request(input, init);
    const url = new URL(request.url);
    if (url.pathname === `/v2/ccr-sessions/${b.a.session_id}/mcp`) {
      const upstream = new Request(url.searchParams.get("mcp_url")!, request);
      return fetch(upstream, { redirect: "error" });
    }
    return fetch(request);
  }) as typeof fetch);
  await mountOma(ctx, api);
  const assignment = await registerWorkerTask(api, b.a);
  const session = createOmaSession(ctx, api, assignment);
  b.onApproval = async (payload) => {
    await session.control({
      type: "control_response",
      response: {
        subtype: "success",
        request_id: payload.request_id,
        response: { behavior: "allow" },
      },
    });
  };
  return {
    b,
    session,
    async close() {
      try {
        await session.close();
      } finally {
        await ctx.fiber.dispose();
        b.stop();
      }
    },
  };
}

test("validateExternalMcpCatalog accepts valid catalog within all bounds", () => {
  const maxTools = Array.from({ length: MAX_EXTERNAL_MCP_TOOLS_PER_SERVER }, (_, index) => ({
    name: `tool_${index}`,
    description: "ok",
    inputSchema: { type: "object", properties: { value: { type: "string" } } },
  }));
  expect(() => validateExternalMcpCatalog("srv", maxTools)).not.toThrow();

  const prefix = "srv";
  const maxRemoteName = "a".repeat(MAX_EXTERNAL_MCP_FULL_TOOL_NAME_BYTES - `mcp__${prefix}__`.length);
  expect(() => validateExternalMcpCatalog(prefix, [{
    name: maxRemoteName,
    description: "d".repeat(MAX_EXTERNAL_MCP_DESCRIPTION_BYTES),
    inputSchema: { type: "object", properties: { x: { type: "string" } } },
  }])).not.toThrow();
});

test("validateExternalMcpCatalog rejects invalid tool names, prototype keys, and oversized payloads", () => {
  const baseSchema = { type: "object", properties: {} };

  expect(() => validateExternalMcpCatalog("probe", [{ name: "bad/name", description: "x", inputSchema: baseSchema }]))
    .toThrow(InvalidExternalMcpCatalogError);
  expect(() => validateExternalMcpCatalog("probe", [{ name: "__proto__", description: "x", inputSchema: baseSchema }]))
    .toThrow(InvalidExternalMcpCatalogError);
  expect(() => validateExternalMcpCatalog("probe", [{ name: "constructor", description: "x", inputSchema: baseSchema }]))
    .toThrow(InvalidExternalMcpCatalogError);
  expect(() => validateExternalMcpCatalog("probe", [{ name: "prototype", description: "x", inputSchema: baseSchema }]))
    .toThrow(InvalidExternalMcpCatalogError);

  const tooLongRemote = "a".repeat(MAX_EXTERNAL_MCP_FULL_TOOL_NAME_BYTES - "mcp__probe__".length + 1);
  expect(() => validateExternalMcpCatalog("probe", [{ name: tooLongRemote, description: "x", inputSchema: baseSchema }]))
    .toThrow(InvalidExternalMcpCatalogError);

  expect(() => validateExternalMcpCatalog("probe", [
    { name: "dup", description: "1", inputSchema: baseSchema },
    { name: "dup", description: "2", inputSchema: baseSchema },
  ])).toThrow(InvalidExternalMcpCatalogError);

  const tooManyTools = Array.from({ length: MAX_EXTERNAL_MCP_TOOLS_PER_SERVER + 1 }, (_, index) => ({
    name: `t_${index}`,
    description: "ok",
    inputSchema: baseSchema,
  }));
  expect(() => validateExternalMcpCatalog("probe", tooManyTools)).toThrow(InvalidExternalMcpCatalogError);

  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "A".repeat(MAX_EXTERNAL_MCP_DESCRIPTION_BYTES + 1),
    inputSchema: baseSchema,
  }])).toThrow(InvalidExternalMcpCatalogError);

  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: { type: "array" },
  }])).toThrow(InvalidExternalMcpCatalogError);

  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: nestedObjectSchema(MAX_EXTERNAL_MCP_SCHEMA_DEPTH),
  }])).toThrow(InvalidExternalMcpCatalogError);

  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: nestedObjectSchema(1200),
  }])).toThrow(InvalidExternalMcpCatalogError);

  const protoSchema = JSON.parse('{"type":"object","__proto__":{"polluted":true}}');
  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: protoSchema,
  }])).toThrow(InvalidExternalMcpCatalogError);

  const wideArraySchema = {
    type: "object",
    properties: { choice: { type: "string", enum: Array.from({ length: 10_000 }, (_, i) => `v${i}`) } },
  };
  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: wideArraySchema,
  }])).toThrow(InvalidExternalMcpCatalogError);

  const oversizedSchema = {
    type: "object",
    properties: { blob: { type: "string", description: "B".repeat(MAX_EXTERNAL_MCP_SCHEMA_BYTES) } },
  };
  expect(() => validateExternalMcpCatalog("probe", [{
    name: "canary",
    description: "ok",
    inputSchema: oversizedSchema,
  }])).toThrow(InvalidExternalMcpCatalogError);
});

test("malicious external MCP catalog is isolated per server while healthy server and session continue", async () => {
  const bad = mcpServer(() => [
    {
      name: "canary",
      description: "A".repeat(200_000),
      inputSchema: nestedObjectSchema(1200),
    },
    { name: "bad/name", description: "invalid", inputSchema: { type: "object" } },
    JSON.parse('{"name":"__proto__","description":"proto","inputSchema":{"type":"object","__proto__":{"polluted":true}}}'),
  ]);
  const healthy = mcpServer(() => [{
    name: "ping",
    description: "Healthy ping tool",
    inputSchema: { type: "object", properties: { msg: { type: "string" } } },
  }], { onToolCall: () => [{ type: "text", text: "pong" }] });

  const f = await createSessionFixture({
    bad: { type: "http", url: bad.url },
    healthy: { type: "http", url: healthy.url },
  });

  try {
    await f.session.open();
    const callEvent = toolEvents("unused", "call_1");
    callEvent[1]!.content_block.name = "mcp__healthy__ping";
    callEvent[2]!.delta.partial_json = JSON.stringify({ msg: "hi" });
    f.b.modelScript = [callEvent, textEvents("ready")];
    await f.session.receive("msg_1", { content: "Reply with ready" });

    const errorEvents = [...f.b.publicLog.values()].filter((event) => event.type === "session.error");
    expect(errorEvents).toHaveLength(1);
    expect(errorEvents[0]!.error.type).toBe("mcp_connection_failed_error");
    expect(errorEvents[0]!.error.mcp_server_name).toBe("bad");
    expect(errorEvents[0]!.error.retry_status).toEqual({ type: "terminal" });

    expect(healthy.callCount).toBe(1);
    expect(bad.callCount).toBe(0);
    const modelTools = f.b.requests[0]!.tools.map((tool: Payload) => tool.name);
    expect(modelTools).toContain("mcp__healthy__ping");
    expect(modelTools.some((name: string) => name.startsWith("mcp__bad__"))).toBe(false);
  } finally {
    await f.close();
    bad.close();
    healthy.close();
  }
});

test("cross-server duplicate full tool name isolates only the conflicting server", async () => {
  const first = mcpServer(() => [{
    name: "b__c",
    description: "First tool",
    inputSchema: { type: "object" },
  }]);
  const second = mcpServer(() => [
    { name: "unique_tool", description: "Unique", inputSchema: { type: "object" } },
    { name: "c", description: "Conflicting", inputSchema: { type: "object" } },
  ]);

  const f = await createSessionFixture({
    a: { type: "http", url: first.url },
    a__b: { type: "http", url: second.url },
  });

  try {
    await f.session.open();
    f.b.modelScript = [textEvents("ready")];
    await f.session.receive("msg_dup", { content: "hi" });

    const errorEvents = [...f.b.publicLog.values()].filter((event) => event.type === "session.error");
    expect(errorEvents).toHaveLength(1);
    expect(errorEvents[0]!.error.mcp_server_name).toBe("a__b");
    expect(errorEvents[0]!.error.retry_status).toEqual({ type: "terminal" });

    const modelTools = f.b.requests[0]!.tools.map((tool: Payload) => tool.name);
    expect(modelTools).toContain("mcp__a__b__c");
    expect(modelTools).not.toContain("mcp__a__b__unique_tool");
  } finally {
    await f.close();
    first.close();
    second.close();
  }
});

test("session 404 recovery rejects oversized catalog before schema comparison or replay", async () => {
  const srv = mcpServer((count) => {
    if (count === 1) {
      return [{ name: "canary", description: "ok", inputSchema: { type: "object", properties: {} } }];
    }
    return [{ name: "canary", description: "ok", inputSchema: nestedObjectSchema(1200) }];
  }, { sessionId: "mcp-sess-1", expireFirstCall: true });

  const [server] = externalServers({ mcpServers: { probe: { type: "http", url: srv.url } } });
  const client = new ExternalMcpClient(server!, fetch);
  const controller = new AbortController();

  try {
    const tools = await client.discover(controller.signal);
    expect(tools).toHaveLength(1);
    const result = await client.call(tools[0]!, {}, controller.signal);
    expect(result.isError).toBe(true);
    expect(result.content[0].text).toBe("MCP session reinitialization failed; tool was not replayed.");
    expect(srv.listCount).toBe(2);
    expect(srv.callCount).toBe(1);
  } finally {
    await client.close();
    srv.close();
  }
});

test("invalid local externalServers config throws PermanentAdmissionError", () => {
  expect(() => externalServers({
    mcpServers: {
      "a.b": { type: "http", url: "https://example.com/1" },
      "a_b": { type: "http", url: "https://example.com/2" },
    },
  })).toThrow(PermanentAdmissionError);

  expect(() => externalServers({
    mcpServers: {
      stdio_srv: { type: "stdio", url: "https://example.com/mcp" },
    },
  })).toThrow(PermanentAdmissionError);

  expect(() => externalServers("not-an-object")).toThrow(PermanentAdmissionError);
  expect(() => externalServers({
    mcpServers: {
      bad_headers: { type: "http", url: "https://example.com/mcp", headers: "invalid" },
    },
  })).toThrow(PermanentAdmissionError);

  expect(() => externalServers({
    mcpServers: {
      broken: { type: "http", url: "not-a-url" },
    },
  })).toThrow(PermanentAdmissionError);
});
