import { runSubagent, subagentScripts } from "./subagent-tools.ts";
import { nativeOutcomes } from "./session-log.ts";
import { createHash } from "node:crypto";
import { expect, test } from "bun:test";
import { Context } from "@deepseek-ai/cordis";
import { ToolCallId } from "@deepseek-ai/dsh-llm";
import { OmaApi } from "../src/api.ts";
import { createOmaSession } from "../src/oma-session.ts";
import { mountOma } from "../src/plugin.ts";
import { mcpServerPrefix } from "../src/external-mcp/server-name.ts";
import { externalServers } from "../src/external-mcp/config.ts";
import { recoverMcpOAuth } from "../src/external-mcp/recovery.ts";
import { SandboxCalls } from "../src/oma-sandbox/client.ts";
import { ExternalMcpClient, mcpInvocation } from "../src/external-mcp/client.ts";
import { registerWorkerTask } from "../src/worker-registration.ts";
import { Backend, textEvents, toolEvents } from "./backend.ts";
import type { Payload } from "../src/json.ts";

function peer(transport: "http" | "sse" | "fallback" = "http", serverName = "peer") {
  const requests: Payload[] = [];
  const httpRequests: { method: string; path: string }[] = [];
  let failDiscovery = false;
  let authenticationStatus: number | undefined;
  let authenticationHeaders: HeadersInit | undefined;
  let readOnlyHint = false;
  let failCall = false;
  let errorResult = false;
  let outputText: string | undefined;
  let outputContent: Payload[] | undefined;
  let protocolErrorCode: number | undefined;
  let hangCall = false;
  let discoveryHold: Promise<void> | undefined;
  const listRequested = Promise.withResolvers<void>();
  const listCompleted = Promise.withResolvers<void>();
  const listAborted = Promise.withResolvers<void>();
  let dispatched = Promise.withResolvers<void>();
  let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
  const disconnected = Promise.withResolvers<void>();
  const server = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(request) {
      const path = new URL(request.url).pathname;
      httpRequests.push({ method: request.method, path });
      if (transport === "fallback" && path === "/legacy" && request.method === "POST")
        return new Response(null, { status: authenticationStatus ?? 400 });
      if (
        request.method === "GET" &&
        (path === "/sse" || (transport === "fallback" && path === "/legacy"))
      ) {
        expect(request.headers.get("Authorization")).toBe("Bearer peer-secret");
        return new Response(
          new ReadableStream<Uint8Array>({
            start(controller) {
              stream = controller;
              controller.enqueue(
                new TextEncoder().encode(
                  "event: endpoint\ndata: /messages\n\n",
                ),
              );
            },
            cancel() {
              disconnected.resolve();
            },
          }),
          { headers: { "Content-Type": "text/event-stream" } },
        );
      }
      if (request.method !== "POST") return new Response(null, { status: 405 });
      expect(request.headers.get("Authorization")).toBe("Bearer peer-secret");
      const body = (await request.json()) as Payload;
      requests.push(body);
      if (authenticationStatus !== undefined) return new Response(null, { status: authenticationStatus, headers: authenticationHeaders });
      if (body.method.startsWith("notifications/"))
        return new Response(null, { status: 202 });
      if (body.method === "server/discover")
        return new Response(null, { status: 404 });
      const reply = (result: Payload) => {
        const message = { jsonrpc: "2.0", id: body.id, result };
        if (transport === "http") return Response.json(message);
        stream!.enqueue(
          new TextEncoder().encode(
            `event: message\ndata: ${JSON.stringify(message)}\n\n`,
          ),
        );
        return new Response(null, { status: 202 });
      };
      if (body.method === "initialize")
        return reply({
          protocolVersion: "2024-11-05",
          capabilities: { tools: {} },
          serverInfo: { name: "peer", version: "1" },
        });
      if (body.method === "tools/list") {
        const aborted = Promise.withResolvers<void>();
        const onAbort = () => { listAborted.resolve(); aborted.resolve(); };
        request.signal.addEventListener("abort", onAbort, { once: true });
        try {
          if (request.signal.aborted) onAbort();
          listRequested.resolve();
          if (discoveryHold) await Promise.race([discoveryHold, aborted.promise]);
          if (request.signal.aborted) return new Response(null, { status: 499 });
        } finally {
          request.signal.removeEventListener("abort", onAbort);
        }
        if (failDiscovery) return new Response(null, { status: 503 });
        if (body.params?.cursor === "page2") listCompleted.resolve();
        const tool = {
          name: "microsoft_docs_fetch",
          description: "Fetch documentation",
          ...(readOnlyHint ? { annotations: { readOnlyHint: true } } : {}),
          inputSchema: {
            type: "object",
            properties: { url: { type: "string" } },
            required: ["url"],
            additionalProperties: false,
          },
        };
        return reply(
          body.params?.cursor === "page2"
            ? {
                tools: [
                  { ...tool, name: "disabled" },
                  { ...tool, name: "second_page" },
                ],
              }
            : { tools: [tool], nextCursor: "page2" },
        );
      }
      if (body.method === "tools/call") {
        dispatched.resolve();
        if (hangCall) return new Promise<Response>(() => {});
        if (failCall) return new Response(null, { status: 503 });
        if (protocolErrorCode !== undefined)
          return Response.json({ jsonrpc: "2.0", id: body.id, error: { code: protocolErrorCode, message: 'unknown tool "microsoft_docs_fetch"' } });
        return reply({
          content: outputContent ?? [
            {
              type: "text",
              text: outputText ?? `Learn document: ${body.params.arguments.url}`,
            },
          ],
          isError: errorResult,
        });
      }
      return new Response(null, { status: 404 });
    },
  });
  return {
    requests,
    httpRequests,
    output: (text: string) => { outputText = text; },
    content: (blocks: Payload[]) => { outputContent = blocks; },
    get dispatched() { return dispatched.promise; },
    disconnected: disconnected.promise,
    listRequested: listRequested.promise,
    listCompleted: listCompleted.promise,
    listAborted: listAborted.promise,
    holdDiscovery: (until: Promise<void>) => { discoveryHold = until; },
    hangCall: () => {
      dispatched = Promise.withResolvers<void>();
      hangCall = true;
    },
    config: {
      mcpServers: {
        [serverName]: {
          type: transport === "fallback" ? "http" : transport,
          url: new URL(transport === "sse" ? "/sse" : transport === "fallback" ? "/legacy" : "/", server.url).href,
          headers: { Authorization: "Bearer peer-secret" },
          tools: [{ name: "disabled", enabled: false }],
        },
      },
    },
    failAuthentication: (status: number, headers?: HeadersInit) => { authenticationStatus = status; authenticationHeaders = headers; },
    readOnly: () => { readOnlyHint = true; },
    recoverAuthentication: () => { authenticationStatus = undefined; },
    failDiscovery: () => {
      failDiscovery = true;
    },
    recoverDiscovery: () => { failDiscovery = false; },
    failCall: () => {
      failCall = true;
    },
    protocolError: (code?: number) => { protocolErrorCode = code; },
    errorResult: () => {
      errorResult = true;
    },
    close: () => server.stop(true),
  };
}

async function fixture(
  transport: "http" | "sse" | "fallback" = "http",
  serverName = "peer",
  extraServers: Payload = {},
  options: { interactiveOAuth?: boolean } = {},
) {
  const p = peer(transport, serverName);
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
            mcp_config: {
              mcpServers: { ...p.config.mcpServers, ...extraServers },
              ...(options.interactiveOAuth && { interactive_oauth: true }),
            },
          },
        })
      : route(request);
  const ctx = new Context();
  let gateway: ((request: Request) => Promise<Response | undefined>) | undefined;
  const api = new OmaApi(b.url, (async (input, init) => {
    const request = new Request(input, init);
    const url = new URL(request.url);
    if (url.pathname === `/v2/ccr-sessions/${b.a.session_id}/mcp`) {
      expect(request.headers.get("Authorization")).toBe(`Bearer ${b.a.ingress_token}`);
      const override = await gateway?.(request.clone());
      if (override) return override;
      const upstream = new Request(url.searchParams.get("mcp_url")!, request);
      upstream.headers.set("Authorization", "Bearer peer-secret");
      return fetch(upstream, { redirect: "error" });
    }
    return fetch(request);
  }) as typeof fetch);
  await mountOma(ctx, api);
  const a = await registerWorkerTask(api, b.a);
  const session = createOmaSession(ctx, api, a);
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
    p,
    b,
    a,
    session,
    ctx,
    api,
    gateway: (handler: (request: Request) => Promise<Response | undefined>) => { gateway = handler; },
    async close() {
      try {
        await session.close();
      } finally {
        await ctx.fiber.dispose();
        b.stop();
        p.close();
      }
    },
  };
}

function mcpEvents(callId = "mcp_call"): Payload[] {
  const events = toolEvents("unused", callId);
  events[1]!.content_block.name = "mcp__peer__microsoft_docs_fetch";
  events[2]!.delta.partial_json = JSON.stringify({
    url: "https://learn.microsoft.com/example",
  });
  return events;
}

test("external configuration rejects unsupported transports, malformed headers and ambiguous names", () => {
  const server = { type: "http", url: "http://localhost/mcp" };
  for (const config of [
    { mcpServers: { peer: { ...server, type: "stdio" } } },
    { mcpServers: { peer: { ...server, url: "file:///secret" } } },
    { mcpServers: { peer: { ...server, headers: { Authorization: 42 } } } },
    {
      mcpServers: {
        peer: { ...server, tools: [{ name: "x", enabled: "false" }] },
      },
    },
    { mcpServers: { "peer.name": server, peer_name: server } },
  ])
    expect(() => externalServers(config)).toThrow();
});

test("external non-authentication discovery failure emits connection error, preserves chat and retries on the next active turn", async () => {
  const f = await fixture();
  try {
    f.p.failDiscovery();
    await f.session.open();
    const errors = [...f.b.publicLog.values()].filter(event => event.type === "session.error");
    expect(errors).toHaveLength(1);
    expect(errors[0]!.error).toEqual({
      type: "mcp_connection_failed_error", mcp_server_name: "peer",
      message: "MCP server connection failed during tool discovery.",
      retry_status: { type: "exhausted" },
    });
    expect(JSON.stringify(errors)).not.toContain("peer-secret");
    expect(f.b.requests).toHaveLength(0);
    f.b.modelScript = [textEvents("still interactive")];
    await f.session.receive("after_connection_failure", { content: "Say still interactive" });
    expect(f.b.requests[0]!.tools.some((tool: Payload) => tool.name.startsWith("mcp__"))).toBe(false);
    expect(f.session.busy).toBe(false);
    expect(f.session.abort.signal.aborted).toBe(false);
    f.p.recoverDiscovery();
    f.b.modelScript = [mcpEvents("recovered_call"), textEvents("Recovered")];
    await f.session.receive("after_connection_recovery", { content: "Fetch documentation", oma_refresh_tools: true });
    expect(f.p.requests.filter(request => request.method === "tools/list").length).toBeGreaterThanOrEqual(2);
    expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(1);
    expect((await nativeOutcomes(f.session))?.recovered_call?.failed).toBe(false);
    expect(f.session.abort.signal.aborted).toBe(false);
  } finally { await f.close(); }
});

test("denied external tools and invalid approved arguments never dispatch", async () => {
  const f = await fixture();
  try {
    await f.session.open();
    let allow = false;
    f.b.onApproval = async (payload) => {
      await f.session.control({
        type: "control_response",
        response: {
          subtype: "success",
          request_id: payload.request_id,
          response: allow
            ? { behavior: "allow", updatedInput: { url: 42 } }
            : { behavior: "deny" },
        },
      });
    };
    const agent = f.session.agent;
    const execute = async (id: string, args: Payload) => {
      const batch = await agent.ctx.tools.execute({
        agent,
        calls: [{ type: "tool-call", id: ToolCallId(id), name: "mcp__peer__microsoft_docs_fetch", arguments: JSON.stringify(args) }],
        signal: new AbortController().signal,
      });
      return batch.results[0]!.result;
    };
    expect((await execute("bad_schema", {})).isError).toBe(true);
    expect(
      (await execute("denied", { url: "https://example.com" })).isError,
    ).toBe(true);
    allow = true;
    expect(
      (await execute("bad_approval", { url: "https://example.com" })).isError,
    ).toBe(true);
    expect(
      f.p.requests.some((request) => request.method === "tools/call"),
    ).toBe(false);
  } finally {
    await f.close();
  }
});

async function isToolCall(request: Request): Promise<boolean> {
  if (request.method !== "POST") return false;
  return ((await request.json()) as Payload).method === "tools/call";
}

for (const [name, reject] of [
  ["a gateway rejection marked not forwarded", () => Response.json(
    { type: "error", error: { type: "api_error", message: "MCP upstream is unavailable" } },
    { status: 502, headers: { "X-Oma-Mcp-Not-Forwarded": "true" } },
  )],
  ["an unreachable OMA gateway", () => fetch("http://127.0.0.1:1/mcp", { method: "POST", body: "{}" })],
] as const) {
  test(`external call stopped by ${name} records a known failure and permits the next turn`, async () => {
    const f = await fixture();
    try {
      await f.session.open();
      let rejecting = true;
      f.gateway(async (request) => rejecting && await isToolCall(request) ? reject() : undefined);
      f.b.modelScript = [mcpEvents(), textEvents("could not fetch")];
      await f.session.receive("not_forwarded", { content: "Fetch documentation" });
      expect(f.session.abort.signal.aborted).toBe(false);
      expect(f.p.requests.filter((request) => request.method === "tools/call")).toHaveLength(0);
      expect(JSON.stringify(f.b.requests[1]!.messages)).toContain("MCP tool call was not executed");
      expect((await nativeOutcomes(f.session)).mcp_call).toMatchObject({ failed: true });

      rejecting = false;
      f.b.modelScript = [mcpEvents("mcp_retry"), textEvents("fetched")];
      await f.session.receive("after_not_forwarded", { content: "Try again" });
      expect(f.session.abort.signal.aborted).toBe(false);
      expect(f.p.requests.filter((request) => request.method === "tools/call")).toHaveLength(1);
    } finally {
      await f.close();
    }
  });
}

test("external transport failures remain native error results without replay or a session block", async () => {
  const f = await fixture();
  try {
    await f.session.open();
    f.p.failCall();
    f.b.modelScript = [mcpEvents(), textEvents("verify external state")];
    await f.session.receive("lost_result", { content: "Fetch documentation" });
    expect(f.session.abort.signal.aborted).toBe(false);
    expect((await nativeOutcomes(f.session)).mcp_call?.text).toContain("Do not retry blindly");
    expect(
      f.p.requests.filter((request) => request.method === "tools/call"),
    ).toHaveLength(1);
    expect(f.b.requests).toHaveLength(2);
    expect(f.b.sandboxCount).toBe(0);
  } finally {
    await f.close();
  }
});

test("interrupting an external call finishes locally and permits a new turn without replay", async () => {
  const f = await fixture();
  let turn: Promise<unknown> | undefined;
  try {
    await f.session.open();
    f.p.hangCall();
    f.b.modelScript = [mcpEvents()];
    turn = f.session
      .receive("interrupted", { content: "Fetch documentation" })
      .catch((error) => error);
    await f.p.dispatched;
    await f.session.control({ type: "interrupt" });
    await turn;
    expect(f.session.abort.signal.aborted).toBe(false);
    expect(Object.values((await nativeOutcomes(f.session)))).toContainEqual({
      text: "Error: Tool call interrupted.",
      failed: true,
    });
    expect(
      f.p.requests.filter((request) => request.method === "tools/call"),
    ).toHaveLength(1);
    expect(f.b.requests).toHaveLength(1);
    f.b.modelScript = [textEvents("continued")];
    await f.session.receive("next", { content: "Continue" });
    expect(f.b.requests).toHaveLength(2);
    expect(
      f.p.requests.filter((request) => request.method === "tools/call"),
    ).toHaveLength(1);
  } finally {
    await f.close();
    await turn;
  }
});

test("external MCP error results are recorded as failed results rather than unknown outcomes", async () => {
  const f = await fixture();
  try {
    await f.session.open();
    f.p.errorResult();
    f.b.modelScript = [
      mcpEvents(),
      textEvents("The server rejected the request"),
    ];
    await f.session.receive("error_result", { content: "Fetch documentation" });
    expect(f.session.abort.signal.aborted).toBe(false);
    expect((await nativeOutcomes(f.session))?.mcp_call?.failed).toBe(true);
    const events = [...f.b.publicLog.values()];
    expect(
      events.some((event) =>
        event.message?.content?.some(
          (block: Payload) =>
            block.tool_use_id === "mcp_call" && block.is_error,
        ),
      ),
    ).toBe(true);
  } finally {
    await f.close();
  }
});

test("registration retains external config and discovers all pages before advertising tools to the model", async () => {
  const f = await fixture();
  try {
    expect(f.a.external_mcp_config).toEqual(f.p.config);
    expect(f.a.mcp_config).not.toEqual(f.p.config);
    await f.session.open();
    f.b.modelScript = [mcpEvents(), textEvents("Document fetched")];
    await f.session.receive("mcp_input", { content: "Fetch documentation" });
    const advertised = f.b.requests[0]!.tools.map((tool: Payload) => tool.name);
    expect(advertised).toContain("mcp__peer__microsoft_docs_fetch");
    expect(advertised).toContain("mcp__peer__second_page");
    expect(advertised).not.toContain("mcp__peer__disabled");
    expect(advertised).not.toContain("Bash");
    const calls = f.p.requests.filter(
      (request) => request.method === "tools/call",
    );
    expect(calls).toHaveLength(1);
    expect(calls[0]!.params).toMatchObject({
      name: "microsoft_docs_fetch",
      arguments: { url: "https://learn.microsoft.com/example" },
    });
    expect(
      f.p.requests.filter((request) => request.method === "tools/list"),
    ).toHaveLength(2);
    const events = [...f.b.publicLog.values()];
    expect(
      events.some(
        (event) =>
          event.request?.tool_name === "mcp__peer__microsoft_docs_fetch",
      ),
    ).toBe(true);
    const result = events
      .flatMap((event) => event.message?.content ?? [])
      .find((block) => block.type === "tool_result");
    expect(result).toMatchObject({
      tool_use_id: "mcp_call",
      tool_name: "mcp__peer__microsoft_docs_fetch",
      is_error: false,
      content: [
        {
          type: "text",
          text: "Learn document: https://learn.microsoft.com/example",
        },
      ],
    });
    expect(f.b.sandboxCount).toBe(0);
  } finally {
    await f.close();
  }
});

test("children use independent external discovery with their own approval and result ownership", async () => {
  const f = await fixture();
  try {
    f.a.launch.subagents = { inlineAgents: true };
    f.session.config.subagents = f.a.launch.subagents;
    await f.session.open();
    f.session.inputId = "parent_input";
    f.b.modelScript = [mcpEvents("child_mcp"), textEvents("child fetched")];
    const report = await runSubagent(f.session, "subagent", { description: "reader", prompt: "Read docs. Fetch docs" });
    expect(report.report).toBe("child fetched");
    expect(
      f.p.requests.filter((request) => request.method === "initialize"),
    ).toHaveLength(2);
    expect(
      f.p.requests.filter((request) => request.method === "tools/list"),
    ).toHaveLength(4);
    const events = [...f.b.publicLog.values()];
    expect(
      events.some(
        (event) =>
          event.session_thread_id === report.subagentId &&
          event.request?.tool_name === "mcp__peer__microsoft_docs_fetch",
      ),
    ).toBe(true);
    expect(
      events.some(
        (event) =>
          event.session_thread_id === report.subagentId &&
          event.message?.content?.some(
            (block: Payload) => block.tool_use_id === "child_mcp",
          ),
      ),
    ).toBe(true);

    // 模拟进程退出时子线程仍在运行，走与重启相同的恢复入口。
    const runtime = f.session.runtime.config;
    const load = runtime.threadMcpContext!;
    const recover = runtime.recoverSandboxCalls!;
    let loads = 0;
    let recoveries = 0;
    let childContext: Awaited<ReturnType<typeof load>> | undefined;
    runtime.threadMcpContext = async thread => {
      loads++;
      return childContext = await load(thread);
    };
    runtime.recoverSandboxCalls = (id, signal, mcp, thread, pending) => {
      recoveries++;
      expect(id).toBe(report.subagentId);
      expect(thread).toBe(id);
      expect(mcp?.config).toBe(childContext!.config);
      expect(mcp?.fetcher).toBe(childContext!.fetcher);
      return recover(id, signal, mcp, thread, pending);
    };
    const thread = f.session.subagents.threads.find(child => child.id === report.subagentId)!;
    thread.status = "running";
    await f.session.subagents.restore();
    expect(loads).toBe(1);
    expect(recoveries).toBe(1);
  } finally {
    await f.close();
  }
});

test("legacy SSE discovery and calls retain headers and root disposal closes the stream", async () => {
  const f = await fixture("sse");
  try {
    await f.session.open();
    f.b.modelScript = [mcpEvents(), textEvents("fetched through SSE")];
    await f.session.receive("sse_input", { content: "Fetch documentation" });
    expect(
      f.p.requests.filter((request) => request.method === "tools/call"),
    ).toHaveLength(1);
    expect(f.b.requests).toHaveLength(2);
    await f.session.close();
    await f.p.disconnected;
  } finally {
    await f.close();
  }
});

test("resuming a session rediscovers external tools without replaying completed calls", async () => {
  const f = await fixture();
  let resumed: ReturnType<typeof createOmaSession> | undefined;
  try {
    await f.session.open();
    f.b.modelScript = [mcpEvents(), textEvents("first done")];
    await f.session.receive("first", { content: "Fetch documentation" });
    await f.session.close();
    f.ctx.ccrv2.forget(f.a.session_id);
    resumed = createOmaSession(f.ctx, f.api, f.a);
    f.b.onApproval = async (payload) => {
      await resumed!.control({
        type: "control_response",
        response: {
          subtype: "success",
          request_id: payload.request_id,
          response: { behavior: "allow" },
        },
      });
    };
    await resumed.open();
    f.b.modelScript = [mcpEvents("second_mcp"), textEvents("second done")];
    await resumed.receive("second", { content: "Fetch again" });
    expect(
      f.p.requests.filter((request) => request.method === "initialize"),
    ).toHaveLength(2);
    expect(
      f.p.requests.filter((request) => request.method === "tools/call"),
    ).toHaveLength(2);
  } finally {
    await resumed?.close();
    await f.close();
  }
});

test("server prefixes count Unicode code points and reject collisions", () => {
  for (const name of ["", "测".repeat(256), "😀".repeat(256)]) {
    expect(() => mcpServerPrefix(name)).toThrow();
  }
  for (const name of ["测".repeat(255), "😀".repeat(255)]) {
    expect(mcpServerPrefix(name)).toMatch(/^mcp_[a-f0-9]{24}$/);
  }
  expect(mcpServerPrefix("peer.name")).toBe("peer_name");
  expect(mcpServerPrefix("peer\n")).toMatch(/^mcp_[a-f0-9]{24}$/);
  expect(mcpServerPrefix("é")).not.toBe(mcpServerPrefix("e\u0301"));
  const server = { type: "http", url: "https://example.com/mcp" };
  expect(() =>
    externalServers({
      mcpServers: {
        "Peer-测试": server,
        [mcpServerPrefix("Peer-测试")]: server,
      },
    }),
  ).toThrow();
});

test("Unicode server aliases preserve remote tool dispatch", async () => {
  const prefix = mcpServerPrefix("Peer-测试");
  expect(prefix).toBe("mcp_68d87f931a770c47d39b414c");
  const f = await fixture("http", "Peer-测试");
  try {
    await f.session.open();
    const events = mcpEvents();
    events[1]!.content_block.name = `mcp__${prefix}__microsoft_docs_fetch`;
    f.b.modelScript = [events, textEvents("Document fetched")];
    await f.session.receive("unicode_input", {
      content: "Fetch documentation",
    });
    expect(f.b.requests[0]!.tools.map((tool: Payload) => tool.name)).toContain(
      `mcp__${prefix}__microsoft_docs_fetch`,
    );
    const calls = f.p.requests.filter(
      (request) => request.method === "tools/call",
    );
    expect(calls).toHaveLength(1);
    expect(calls[0]!.params.name).toBe("microsoft_docs_fetch");
  } finally {
    await f.close();
  }
});


test("external InvalidParams response records known failure and permits next real call", async () => {
  const f = await fixture();
  try {
    await f.session.open();
    f.p.protocolError(-32602);
    f.b.modelScript = [mcpEvents(), textEvents("The tool no longer exists")];
    await f.session.receive("missing_tool", { content: "Fetch documentation" });
    expect(f.session.abort.signal.aborted).toBe(false);
    expect((await nativeOutcomes(f.session))?.mcp_call?.failed).toBe(true);
    expect((await nativeOutcomes(f.session))?.mcp_call?.text).toContain('unknown tool "microsoft_docs_fetch"');
    f.p.protocolError();
    f.b.modelScript = [mcpEvents("next_call"), textEvents("Fetched successfully")];
    await f.session.receive("next_input", { content: "Fetch documentation again" });
    expect(f.session.abort.signal.aborted).toBe(false);
    expect((await nativeOutcomes(f.session))?.next_call?.failed).toBe(false);
    expect(f.p.requests.filter((r) => r.method === "tools/call")).toHaveLength(2);
  } finally { await f.close(); }
});

test("external server InternalError keeps unknown outcome without replay", async () => {
  const f = await fixture();
  try {
    await f.session.open();
    f.p.protocolError(-32603);
    f.b.modelScript = [mcpEvents(), textEvents("verify state")];
    await f.session.receive("server_error", { content: "Fetch documentation" });
    expect((await nativeOutcomes(f.session)).mcp_call?.text).toContain("Do not retry blindly");
    expect(f.session.abort.signal.aborted).toBe(false);
    expect(f.p.requests.filter((r) => r.method === "tools/call")).toHaveLength(1);
  } finally { await f.close(); }
});

for (const status of [401, 403]) {
  test(`external MCP ${status} discovery emits a public authentication error and leaves chat usable`, async () => {
    const f = await fixture();
    try {
      f.p.failAuthentication(status, status === 401 ? MCP_OAUTH_CHALLENGE : undefined);
      await f.session.open();
      const errors = [...f.b.publicLog.values()].filter(event => event.type === "session.error");
      expect(errors).toHaveLength(1);
      expect(errors[0]!.error).toEqual({
        type: "mcp_authentication_failed_error", mcp_server_name: "peer",
        message: "MCP server authentication failed during tool discovery.",
        retry_status: { type: "exhausted" },
      });
      expect(JSON.stringify(errors)).not.toContain("peer-secret");
      expect(JSON.stringify(errors)).not.toContain(String(f.p.config.mcpServers.peer!.url));
      expect(f.b.requests).toHaveLength(0);
      f.b.modelScript = [textEvents("still interactive")];
      await f.session.receive("after_auth_failure", { content: "Say still interactive" });
      expect(f.b.requests).toHaveLength(1);
      expect(f.b.requests[0]!.tools.some((tool: Payload) => tool.name.startsWith("mcp__"))).toBe(false);
      expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(0);
      expect(f.session.abort.signal.aborted).toBe(false);
      expect(f.session.busy).toBe(false);
    } finally { await f.close(); }
  });
}

test("authentication failure disables only its server and preserves healthy real MCP dispatch", async () => {
  const healthy = peer("http", "healthy");
  const f = await fixture("http", "peer", healthy.config.mcpServers);
  try {
    f.p.failAuthentication(401);
    await f.session.open();
    const call = mcpEvents();
    call[1]!.content_block.name = "mcp__healthy__microsoft_docs_fetch";
    f.b.modelScript = [call, textEvents("healthy server succeeded")];
    await f.session.receive("healthy_after_auth_failure", { content: "Fetch with healthy" });
    const tools = f.b.requests[0]!.tools.map((tool: Payload) => tool.name);
    expect(tools).toContain("mcp__healthy__microsoft_docs_fetch");
    expect(tools.some((name: string) => name.startsWith("mcp__peer__"))).toBe(false);
    expect(healthy.requests.filter(request => request.method === "tools/call")).toHaveLength(1);
    expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(0);
    expect([...f.b.publicLog.values()].filter(event => event.type === "session.error")).toHaveLength(1);
  } finally { await f.close(); healthy.close(); }
});

function within<T>(promise: Promise<T>, ms: number): Promise<T> {
  return Promise.race([
    promise,
    new Promise<T>((_, reject) => setTimeout(() => reject(new Error(`not settled within ${ms}ms`)), ms)),
  ]);
}

test("parallel discovery failures are reported in configuration order", async () => {
  const second = peer("http", "second");
  const f = await fixture("http", "peer", second.config.mcpServers);
  try {
    f.p.failDiscovery();
    f.p.holdDiscovery(new Promise(resolve => setTimeout(resolve, 200)));
    second.failAuthentication(401);
    await f.session.open();
    const errors = [...f.b.publicLog.values()].filter(event => event.type === "session.error").map(event => event.error);
    expect(errors).toEqual([
      expect.objectContaining({ type: "mcp_connection_failed_error", mcp_server_name: "peer" }),
      expect.objectContaining({ type: "mcp_authentication_failed_error", mcp_server_name: "second" }),
    ]);
  } finally { await f.close(); second.close(); }
});

for (const [firstTransport, secondTransport] of [["http", "http"], ["sse", "sse"], ["http", "sse"]] as const) {
  test(`stopping parallel ${firstTransport}/${secondTransport} discovery cancels every HTTP request and closes SSE streams`, async () => {
    const second = peer(secondTransport, "second");
    const f = await fixture(firstTransport, "peer", second.config.mcpServers);
    let opening: Promise<void> | undefined;
    try {
      const never = new Promise<void>(() => {});
      f.p.holdDiscovery(never);
      second.holdDiscovery(never);
      opening = f.session.open();
      await within(Promise.all([f.p.listRequested, second.listRequested]), 5_000);
      expect(f.b.requests).toHaveLength(0);
      f.session.stop();
      await expect(within(opening, 5_000)).rejects.toThrow();
      await within(Promise.all([f.p.listAborted, second.listAborted]), 5_000);
      if (firstTransport === "sse") await within(f.p.disconnected, 5_000);
      if (secondTransport === "sse") await within(second.disconnected, 5_000);
      expect(f.b.requests).toHaveLength(0);
      expect([...f.b.publicLog.values()].filter(event => event.type === "session.error")).toHaveLength(0);
    } finally {
      f.session.stop();
      await opening?.catch(() => {});
      await f.close();
      second.close();
    }
  });
}

test("stopping discovery closes an SSE server that already returned its tool catalog", async () => {
  const healthy = peer("sse", "healthy");
  const f = await fixture("http", "peer", healthy.config.mcpServers);
  let opening: Promise<void> | undefined;
  try {
    f.p.holdDiscovery(new Promise<void>(() => {}));
    opening = f.session.open();
    await within(Promise.all([f.p.listRequested, healthy.listCompleted]), 5_000);
    f.session.stop();
    await expect(within(opening, 5_000)).rejects.toThrow();
    await within(Promise.all([f.p.listAborted, healthy.disconnected]), 5_000);
    expect(healthy.requests.filter(request => request.method === "tools/list")).toHaveLength(2);
    expect(f.b.requests).toHaveLength(0);
    expect([...f.b.publicLog.values()].filter(event => event.type === "session.error")).toHaveLength(0);
  } finally {
    f.session.stop();
    await opening?.catch(() => {});
    await f.close();
    healthy.close();
  }
});

test("failed SSE discovery closes its stream while another server is still discovering", async () => {
  const healthy = peer("http", "healthy");
  const f = await fixture("sse", "peer", healthy.config.mcpServers);
  const release = Promise.withResolvers<void>();
  let opening: Promise<void> | undefined;
  try {
    f.p.failDiscovery();
    f.p.holdDiscovery(healthy.listRequested);
    healthy.holdDiscovery(release.promise);
    opening = f.session.open();
    await within(f.p.disconnected, 5_000);
    expect(f.b.requests).toHaveLength(0);
    expect(healthy.requests.filter(request => request.method === "tools/list")).toHaveLength(1);
    release.resolve();
    await within(opening, 5_000);
    f.b.modelScript = [textEvents("healthy server ready")];
    await f.session.receive("failed_sse_discovery", { content: "List tools" });
    const tools = f.b.requests[0]!.tools.map((tool: Payload) => tool.name).filter((name: string) => name.startsWith("mcp__"));
    expect(tools).toEqual(["mcp__healthy__microsoft_docs_fetch", "mcp__healthy__second_page"]);
    expect([...f.b.publicLog.values()].filter(event => event.type === "session.error").map(event => event.error)).toEqual([
      expect.objectContaining({ type: "mcp_connection_failed_error", mcp_server_name: "peer" }),
    ]);
  } finally {
    release.resolve();
    await opening?.catch(() => {});
    await f.close();
    healthy.close();
  }
});

test("external servers are discovered in parallel and registered in configuration order", async () => {
  const second = peer("http", "second");
  const f = await fixture("http", "peer", second.config.mcpServers);
  try {
    f.p.holdDiscovery(second.listCompleted);
    await within(f.session.open(), 5_000);
    f.b.modelScript = [textEvents("both servers ready")];
    await f.session.receive("parallel_discovery", { content: "List tools" });
    const tools = f.b.requests[0]!.tools.map((tool: Payload) => tool.name).filter((name: string) => name.startsWith("mcp__"));
    expect(tools).toEqual([
      "mcp__peer__microsoft_docs_fetch",
      "mcp__peer__second_page",
      "mcp__second__microsoft_docs_fetch",
      "mcp__second__second_page",
    ]);
  } finally { await f.close(); second.close(); }
});

for (const status of [401, 403]) {
  test(`external MCP ${status} after discovery is a known authentication rejection and chat stays usable`, async () => {
    const f = await fixture();
    try {
      await f.session.open();
      f.p.failAuthentication(status, status === 401 ? { "X-Oma-Mcp-OAuth-Required": "true" } : undefined);
      f.b.modelScript = [mcpEvents(), textEvents("unavailable")];
      await f.session.receive("archived_credential", { content: "Fetch documentation" });
      expect(f.session.abort.signal.aborted).toBe(false);
      expect((await nativeOutcomes(f.session))?.mcp_call).toMatchObject({
        failed: true,
        text: expect.stringContaining("MCP server authentication failed during tool execution."),
      });
      const errors = [...f.b.publicLog.values()].filter(event => event.type === "session.error");
      expect(errors).toHaveLength(1);
      expect(errors[0]!.error).toMatchObject({ type: "mcp_authentication_failed_error", mcp_server_name: "peer", retry_status: { type: "exhausted" } });
      expect(JSON.stringify(errors)).not.toContain("peer-secret");
      expect(JSON.stringify(errors)).not.toContain(String(f.p.config.mcpServers.peer!.url));
      f.b.modelScript = [textEvents("still interactive")];
      await f.session.receive("after_archival", { content: "Say still interactive" });
      expect(f.session.abort.signal.aborted).toBe(false);
      expect(f.session.busy).toBe(false);
    } finally { await f.close(); }
  });
}


test("large external MCP results persist once in the session sandbox before public and model preview", async () => {
 const f = await fixture();
 const text = "x".repeat(50000) + "hidden-middle-result" + "y".repeat(50000);
 const files = new Map<string, string>();
 f.p.output(text);
 f.b.onTool = async params => {
  expect(params.name).toBe("write");
  expect(params.arguments.file_path).toMatch(/^\/mnt\/user-data\/tool_results\/mcp_[a-f0-9-]+\.txt$/);
  files.set(params.arguments.file_path, params.arguments.content);
  return { content: [{type:"text",text:"File written"}] };
 };
 try {
  await f.session.open();
  f.b.modelScript = [mcpEvents(), textEvents("saved")];
  await f.session.receive("large_mcp", {content:"Fetch documentation"});
  expect(files.size).toBe(1);
  expect([...files.values()]).toEqual([text]);
  const path = [...files.keys()][0]!;
  const blocks = [...f.b.publicLog.values()].flatMap(event => event.message?.content ?? []);
  const result = blocks.find(block => block.type === "tool_result" && block.tool_use_id === "mcp_call")!;
  const preview = JSON.stringify(result.content);
  expect(preview).toContain(path);
  expect(preview).not.toContain("hidden-middle-result");
  expect(preview.length).toBeLessThan(4096);
  expect(JSON.stringify(f.b.requests[1])).toContain(path);
  expect(JSON.stringify(f.b.requests[1])).not.toContain("hidden-middle-result");
  expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(1);
  expect(Object.keys((await nativeOutcomes(f.session)) ?? {})).toEqual(["mcp_call"]);
 } finally { await f.close(); }
});

test("completed external image result is a known capability error without blocking or replay", async () => {
 const f=await fixture();
 f.p.content([{type:"text",text:"source text"},{type:"image",mimeType:"image/png",data:"iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAG0lEQVR4nAAOAPH/Av8AAAD/AAQBAP//AAADAB0vBATh2sXgAAAAAElFTkSuQmCC"}]);
 try {
  await f.session.open();f.b.modelScript=[mcpEvents(),textEvents("unsupported picture")];
  await f.session.receive("image_mcp",{content:"Read controlled result"});
  expect(f.session.abort.signal.aborted).toBe(false);
  expect((await nativeOutcomes(f.session)).mcp_call).toMatchObject({failed:true});
  expect((await nativeOutcomes(f.session)).mcp_call?.text).toContain("unsupported non-text content");
  expect(f.p.requests.filter(r=>r.method==="tools/call")).toHaveLength(1);
  expect(f.b.requests).toHaveLength(2);
  f.b.modelScript=[textEvents("still interactive")];await f.session.receive("after_image",{content:"Continue text"});
  expect(f.session.abort.signal.aborted).toBe(false);expect(f.session.busy).toBe(false);
 } finally {await f.close();}
});

test("new primary input refreshes changed MCP URL without replaying earlier tool calls", async () => {
 const f=await fixture();
 const next=peer();
 try {
  await f.session.open();
  f.b.modelScript=[mcpEvents("before_update"),textEvents("before"),mcpEvents("after_update"),textEvents("after"),mcpEvents("unchanged_call"),textEvents("unchanged")];
  await f.session.receive("before_input",{content:"Fetch before update",oma_refresh_tools:true});
  f.p.config.mcpServers.peer=next.config.mcpServers.peer;
  await f.session.receive("after_input",{content:"Fetch after update",oma_refresh_tools:true});
  expect(f.p.requests.filter(request=>request.method==="tools/call")).toHaveLength(1);
  expect(next.requests.filter(request=>request.method==="tools/call")).toHaveLength(1);
  expect(next.requests.filter(request=>request.method==="tools/list")).toHaveLength(2);
  await f.session.receive("unchanged_input",{content:"Fetch unchanged",oma_refresh_tools:true});
  expect(next.requests.filter(request=>request.method==="tools/call")).toHaveLength(2);
  expect(next.requests.filter(request=>request.method==="tools/list")).toHaveLength(2);
  const config=f.p.config as {mcpServers:Payload};config.mcpServers={};
  f.b.onModel=async request=>{expect((request.tools??[]).map((tool:Payload)=>tool.name)).not.toContain("mcp__peer__microsoft_docs_fetch");return textEvents("tools removed");};
  await f.session.receive("removed_input",{content:"No external tools",oma_refresh_tools:true});
  expect(next.requests.filter(request=>request.method==="tools/call")).toHaveLength(2);
  expect(f.b.processed).toEqual(["before_input","after_input","unchanged_input","removed_input"]);
 } finally {await f.close();next.close();}
});

test("primary tool refresh replaces builtin advertisements without removing external tools",async()=>{
 const f=await fixture();
 const route=f.b.route.bind(f.b);
 let tools=["Read"];
 f.b.route=async request=>new URL(request.url).pathname===`/v2/sessions/${f.b.a.session_id}`
 ? Response.json({session_context:{runtime_tools:tools,mcp_config:f.p.config}}):route(request);
 try {
  await f.session.open();
  f.b.onModel=async request=>{
   const names=(request.tools??[]).map((tool:Payload)=>tool.name);
   expect(names.includes("Read")).toBe(tools.includes("Read"));
   expect(names).toContain("mcp__peer__microsoft_docs_fetch");
   expect(names).not.toContain("Bash");
   return textEvents("current tools");
  };
  await f.session.receive("builtin_added",{content:"Inspect tool list",oma_refresh_tools:true});
  tools=[];
  await f.session.receive("builtin_removed",{content:"Inspect changed tool list",oma_refresh_tools:true});
 } finally {await f.close();}
});

test("interrupt during a tool-context refresh prevents model and tool dispatch",async()=>{
 const f=await fixture();
 try {
  await f.session.open();
  const requested=Promise.withResolvers<void>();
  const release=Promise.withResolvers<void>();
  const route=f.b.route.bind(f.b);
  f.b.route=async request=>{
   if(new URL(request.url).pathname===`/v2/sessions/${f.b.a.session_id}`) {requested.resolve();await release.promise;}
   return route(request);
  };
  const running=f.session.receive("refresh_interrupted",{content:"Do not dispatch after interrupt",oma_refresh_tools:true});
  await requested.promise;
  await f.session.control({type:"interrupt"});
  release.resolve();
  await running;
  expect(f.b.requests).toHaveLength(0);
  expect(f.p.requests.filter(request=>request.method==="tools/call")).toHaveLength(0);
 } finally {await f.close();}
});


test("predefined MCP child owns its pinned endpoint while self and root retain theirs", async () => {
  const f = await fixture();
  const expert = peer();
  const contexts: string[] = [];
  const route = f.b.route.bind(f.b);
  f.api.assignments.set(f.a.session_id, f.a);
  f.a.launch.subagents = { inlineAgents: false, agents: [
    { name: "expert", description: "fixed A", systemPrompt: "Read A", tools: [], agentSnapshot: { id: "agent_A", version: 1 } },
    { name: "self", description: "self B", systemPrompt: "Read B", tools: [], agentSnapshot: { id: "agent_B", version: 1 } },
  ] };
  f.session.runtime.config.subagents = f.a.launch.subagents;
  f.b.route = async (request) => {
    if (new URL(request.url).pathname === `/v2/sessions/${f.a.session_id}`) {
      const threadId = request.headers.get("X-OMA-Session-Thread-ID");
      const thread = f.session.subagents.threads?.find(t => t.id === threadId);
      contexts.push(thread?.name ?? "root");
      return Response.json({ session_context: { runtime_tools: [], mcp_config: thread?.name === "expert" ? expert.config : f.p.config } });
    }
    return route(request);
  };
  const scopes: { endpoint: string; threadId: string | null }[] = [];
  const originalFetcher = f.api.fetcher;
  Object.defineProperty(f.api, "fetcher", { value: (async (input, init) => {
    const request = new Request(input, init);
    const url = new URL(request.url);
    if (url.pathname.endsWith("/mcp") && url.searchParams.has("mcp_url")) {
      scopes.push({ endpoint: url.searchParams.get("mcp_url")!, threadId: request.headers.get("X-OMA-Session-Thread-ID") });
    }
    return originalFetcher(input, init);
  }) as typeof fetch });
  try {
    await f.session.open();
    f.b.modelScript = [mcpEvents("root_before_children"), textEvents("root report")];
    await f.session.receive("root_before_children", { content: "Read documentation" });
    for (const name of ["expert", "self"]) {
      subagentScripts(f.b, [textEvents("received report")], [mcpEvents(`read_${name}`), textEvents(`${name} report`)]);
      await runSubagent(f.session, "subagent", { agent_preset: `${f.session.id}/${name}`, description: name, prompt: "Read documentation" });
      await f.session.subagents.wait();
      await f.session.agent.whenIdle();
    }
    expect(expert.requests.filter(r => r.method === "tools/call")).toHaveLength(1);
    expect(f.p.requests.filter(r => r.method === "tools/call")).toHaveLength(2);
    expect(contexts.filter(name => name !== "root")).toEqual(["expert", "expert", "expert", "self", "self", "self"]);
    const expertThread = f.session.subagents.threads!.find(t => t.name === "expert")!;
    const selfThread = f.session.subagents.threads!.find(t => t.name === "self")!;
    expect(scopes.some(s => s.endpoint === expert.config.mcpServers.peer.url && s.threadId === expertThread.id)).toBe(true);
    expect(scopes.some(s => s.endpoint === f.p.config.mcpServers.peer.url && s.threadId === selfThread.id)).toBe(true);
    expect(scopes.some(s => s.endpoint === f.p.config.mcpServers.peer.url && s.threadId === null)).toBe(true);
  } finally {
    await f.close();
    expert.close();
  }
});

test("completed external NUL result emits safe durability stages without logging content",async()=>{
 const f=await fixture();const marker="private-NUL-"+String.fromCharCode(0)+"-source";f.p.output(marker);
 const records:Payload[]=[];const previous=console.info;
 console.info=(line:unknown)=>{try {const value=JSON.parse(String(line));if(value.event==="ccrv2_tool_result_durability")records.push(value);}catch{}};
 try {
  await f.session.open();f.b.modelScript=[mcpEvents(),textEvents("finished")];
  await f.session.receive("nul_durable",{content:"Read controlled result"});
  expect((await nativeOutcomes(f.session)).mcp_call?.text).toBe(marker);
  expect(f.session.abort.signal.aborted).toBe(false);expect(f.p.requests.filter(r=>r.method==="tools/call")).toHaveLength(1);
  expect(records.map(r=>r.phase)).toEqual(["start","confirmed"]);
  expect(records.every(r=>r.session_ref===createHash("sha256").update(f.a.session_id).digest("hex") && r.call_ref===createHash("sha256").update("mcp_call").digest("hex") && r.has_nul===true && r.text_utf16_units===marker.length)).toBe(true);
  expect(JSON.stringify(records)).not.toContain(marker);expect(records.every(r=>!("text" in r) && !("input" in r) && !("session_id" in r) && !("call_id" in r))).toBe(true);
 } finally {console.info=previous;await f.close();}
});

for (const status of [401, 403]) {
 test(`unchanged MCP configuration recovers discovery after ${status}`,async()=>{
  const f=await fixture();
  try {
   f.p.failAuthentication(status);
   await f.session.open();
   f.b.modelScript=[textEvents("still interactive")];
   await f.session.receive("authentication_failure",{content:"Say still interactive",oma_refresh_tools:true});
   expect(f.b.requests[0]!.tools.some((tool:Payload)=>tool.name.startsWith("mcp__"))).toBe(false);
   const before=f.p.requests.length;
   f.p.recoverAuthentication();
   f.b.modelScript=[mcpEvents("after_credentials_rotated"),textEvents("recovered")];
   await f.session.receive("authentication_recovered",{content:"Fetch documentation",oma_refresh_tools:true});
   expect(f.b.requests[1]!.tools.map((tool:Payload)=>tool.name)).toContain("mcp__peer__microsoft_docs_fetch");
   expect(f.p.requests.length).toBeGreaterThan(before);
   expect(f.p.requests.filter(request=>request.method==="tools/call")).toHaveLength(1);
   expect(f.b.processed).toEqual(["authentication_failure","authentication_recovered"]);
   expect(f.session.abort.signal.aborted).toBe(false);
   expect(f.session.busy).toBe(false);
   expect([...f.b.publicLog.values()].filter(event=>event.type==="session.error").every(event=>event.error.type==="mcp_authentication_failed_error")).toBe(true);
  } finally {await f.close();}
 });
}


test("URL MCP automatically falls back after rejected Streamable HTTP and executes through real SSE", async () => {
  const f = await fixture("fallback");
  try {
    await f.session.open();
    f.b.modelScript = [mcpEvents(), textEvents("fetched through automatic SSE fallback")];
    await f.session.receive("fallback_input", { content: "Fetch documentation" });
    expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(1);
    const firstPost = f.p.httpRequests.findIndex(request => request.method === "POST" && request.path === "/legacy");
    const firstGet = f.p.httpRequests.findIndex(request => request.method === "GET" && request.path === "/legacy");
    expect(firstPost).toBeGreaterThanOrEqual(0);
    expect(firstGet).toBeGreaterThan(firstPost);
    await f.session.close();
    await f.p.disconnected;
  } finally { await f.close(); }
});

for (const status of [401, 403]) {
  test(`URL MCP authentication ${status} never falls back to legacy SSE`, async () => {
    const p = peer("fallback");
    const client = new ExternalMcpClient(externalServers(p.config)[0]);
    try {
      p.failAuthentication(status);
      await expect(client.discover(new AbortController().signal)).rejects.toThrow();
      expect(client.authenticationFailed).toBe(true);
      expect(p.httpRequests.some(request => request.method === "GET")).toBe(false);
    } finally { await client.close(); p.close(); }
  });
}

const MCP_OAUTH_CHALLENGE = { "WWW-Authenticate": 'Bearer resource_metadata="https://peer.example/.well-known/oauth-protected-resource"' };
const MCP_MIXED_CHALLENGE = { "WWW-Authenticate": 'Basic realm="a,b", bEaReR realm="peer", resource_metadata = "https://peer.example/.well-known/oauth-protected-resource"' };

for (const [status, challenge] of [
  [401, undefined],
  [401, { "WWW-Authenticate": "Bearer" }],
  [401, { "WWW-Authenticate": 'Bearer realm="peer", Basic realm="a, Bearer resource_metadata=\\"https://example.com\\""' }],
  [401, { "WWW-Authenticate": 'Bearer realm="peer", Basic resource_metadata="https://example.com"' }],
  [403, MCP_OAUTH_CHALLENGE],
] as const) {
  test(`普通 ${status} 不触发 OAuth`, async () => {
    const p = peer();
    const client = new ExternalMcpClient(externalServers({ ...p.config, interactive_oauth: true })[0]!);
    try {
      const [tool] = await client.discover(new AbortController().signal);
      p.failAuthentication(status, challenge);
      let authorizations = 0;
      const result = await client.call(tool!, { url: "https://example.com" }, new AbortController().signal, undefined, async () => { authorizations++; });
      expect(result.isError).toBe(true);
      expect(authorizations).toBe(0);
    } finally { await client.close(); p.close(); }
  });
}

for (const readOnly of [false, true]) {
  test(`MCP OAuth 恢复后${readOnly ? "只读继续原调用" : "结果未知的写操作不重放"}`, async () => {
    const p = peer();
    const client = new ExternalMcpClient(externalServers({ ...p.config, interactive_oauth: true })[0]!);
    try {
      if (readOnly) p.readOnly();
      const [tool] = await client.discover(new AbortController().signal);
      p.failAuthentication(401, readOnly ? { "X-Oma-Mcp-OAuth-Required": "true" } : MCP_MIXED_CHALLENGE);
      let authorizations = 0;
      const result = await client.call(tool!, { url: "https://example.com" }, new AbortController().signal, undefined, async () => {
        authorizations++;
        p.recoverAuthentication();
      });
      expect(authorizations).toBe(1);
      expect(p.requests.filter(request => request.method === "tools/call")).toHaveLength(readOnly ? 2 : 1);
      expect(result.isError).toBe(!readOnly);
      if (!readOnly) expect(JSON.stringify(result)).toContain("结果未知");
    } finally { await client.close(); p.close(); }
  });
}

test("首次授权发现的真实 MCP 工具应保留到下一轮", async () => {
  const f = await fixture("http", "peer", {}, { interactiveOAuth: true });
  try {
    f.p.failAuthentication(401, MCP_OAUTH_CHALLENGE);
    await f.session.open();
    const connect = mcpEvents("connect_1");
    connect[1]!.content_block.name = "mcp__peer__connect";
    connect[2]!.delta.partial_json = "{}";
    f.b.onApproval = async payload => {
      const oauth = payload.request.subtype === "request_oauth";
      if (oauth) f.p.recoverAuthentication();
      await f.session.control({
        type: "control_response",
        response: { subtype: "success", request_id: payload.request_id, response: {
          behavior: "allow",
          ...(oauth ? { externalResult: { isError: false, content: [{ type: "text", text: '{"authorized":true}' }] } } : {}),
        } },
      });
    };
    f.b.modelScript = [connect, textEvents("Connected")];
    await f.session.receive("oauth_connect", { content: "Connect peer" });
    const discoveries = f.p.requests.filter(request => request.method === "tools/list").length;
    f.b.modelScript = [mcpEvents("after_oauth"), textEvents("Fetched")];
    await f.session.receive("oauth_next_turn", { content: "Fetch documentation", oma_refresh_tools: true });
    expect(f.p.requests.filter(request => request.method === "tools/list")).toHaveLength(discoveries);
    expect(f.p.requests.filter(request => request.method === "tools/call")).toHaveLength(1);
    expect((await nativeOutcomes(f.session))?.after_oauth?.failed).toBe(false);
  } finally { await f.close(); }
});

test("MCP 重新授权后仅以获准参数派发一次，未知结果保留", async () => {
  const p = peer();
  const backend = new Backend();
  const server = externalServers(p.config)[0]!;
  const client = new ExternalMcpClient(server);
  const signal = new AbortController().signal;
  try {
    await backend.ready;
    const api = new OmaApi(backend.url);
    api.assignments.set(backend.a.session_id,backend.a);
    backend.route = async request => {
      expect(new URL(request.url).searchParams.get("resume")).toBe("1");
      return Response.json({authorized:true});
    };
    const sandbox = new SandboxCalls(api,backend.a.session_id);
    const [tool] = await client.discover(signal);
    const args = {url:"https://docs.example/test"};
    const reordered = {...tool!, inputSchema:Object.fromEntries(Object.entries(tool!.inputSchema).reverse())};
    const state = {invocation:mcpInvocation(reordered,args),dispatched:false};
    expect(state.invocation).toBe(mcpInvocation(tool!,args));
    const call = {callId:"original",name:tool!.name,arguments:JSON.stringify(args)};
    const run = () => recoverMcpOAuth(call,state,server,fetch,sandbox,signal,async id => {
      expect(id).toBe(call.callId);
      expect(p.requests.filter(r => r.method === "tools/call")).toHaveLength(0);
      state.dispatched = true;
    });
    call.arguments = "{}";
    expect((await run()).errorCode).toBe("TOOL_NOT_STARTED");
    call.arguments = JSON.stringify(args);
    expect((await run()).isError).toBe(false);
    expect((await run()).errorCode).toBe("TOOL_OUTCOME_UNKNOWN");
    expect(p.requests.filter(r => r.method === "tools/call")).toHaveLength(1);
    const interrupt = new AbortController();
    const legacy = {invocation: mcpInvocation(tool!,args,true)};
    p.hangCall();
    const recovered = recoverMcpOAuth(call,legacy,server,fetch,sandbox,signal,async () => {}, "sthr_reader",
      {interrupt:interrupt.signal,blocking(){}});
    await p.dispatched;
    interrupt.abort();
    expect((await recovered).errorCode).toBe("TOOL_OUTCOME_UNKNOWN");
  } finally {await client.close();backend.stop();p.close();}
});
