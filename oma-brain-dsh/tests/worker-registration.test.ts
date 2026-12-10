import { expect, test } from "bun:test";
import { OmaApi, HttpError } from "../src/api.ts";
import { registerWorkerTask, validateBrainTask } from "../src/worker-registration.ts";
import { PermanentAdmissionError } from "../src/claim.ts";
import { validateAssignment } from "../src/assignment.ts";
import { createOmaCcrClient } from "../src/oma-ccrv2.ts";
import { assignment } from "./backend.ts";
import { canonicalTraceParent } from "../src/observability/trace-context.ts";

test("registration rejects conflicts and stale epochs", async () => {
 const task = { session_id: "cse", worker_epoch: 1, ingress_token: "ingress", model_token: "model" };
 const conflict = new OmaApi("http://oma.test", (async (_url, _init) => new Response(null, {status:409})) as typeof fetch);
 await expect(registerWorkerTask(conflict, task)).rejects.toBeInstanceOf(HttpError);
 const stale = new OmaApi("http://oma.test", (async (_url, _init) => Response.json({worker_epoch:"2"})) as typeof fetch);
 await expect(registerWorkerTask(stale, task)).rejects.toThrow("does not match");
 for (const value of [null, [], {}, {...task, worker_epoch:0}, {...task, ingress_token:""}]) expect(() => validateBrainTask(value)).toThrow();
});

test("registration rejects missing and malformed session context envelopes", async () => {
 const a = assignment();
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token};
 for (const response of [{model:a.launch.model, cwd:a.launch.work_dir}, {session_context:null}, {session_context:[]}, {session_context:"invalid"}]) {
  const api = new OmaApi("http://oma.test", (async (url, init) => Response.json(
   new Request(url, init).method === "POST" ? {worker_epoch:String(a.worker_epoch)} : response,
  )) as typeof fetch);
  await expect(registerWorkerTask(api, task)).rejects.toThrow("Invalid session_context");
  await expect(registerWorkerTask(api, task)).rejects.toBeInstanceOf(PermanentAdmissionError);
 }
});

test("claim admission reuses CCR registration and session context", async () => {
 const a = assignment();
 a.launch.environment_prompt = "# Managed-agent environment";
 a.launch.memory_catalog_prompt = "<attached_memory_stores/>";
 a.launch.tools = ["Read", "Grep"];
 a.launch.models = { [a.launch.model]: { id: a.launch.model, api_backend: "messages", context_window: 200000, max_output_tokens: 32000 } };
 a.launch.tool_permissions = { read: "allow", grep: "ask" };
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token};
 const calls: Request[] = [];
 const api = new OmaApi("http://oma.test", (async (url, init) => {
  const request = new Request(url, init); calls.push(request);
  return Response.json(request.method === "POST" ? {worker_epoch:String(a.worker_epoch)} : {session_context: {
   cwd:a.launch.work_dir, model:a.launch.model, models:a.launch.models, system_prompt:a.launch.system,
   append_system_prompt:a.launch.environment_prompt, memory_catalog_prompt:a.launch.memory_catalog_prompt, runtime_skills:a.launch.skills, subagents:a.launch.subagents, runtime_tools:["Read"],
   runtime_tool_permissions:a.launch.tool_permissions,
  }});
 }) as typeof fetch);
 const result = await registerWorkerTask(api, task);
 expect(result.ingress_token).toBe(task.ingress_token);
 expect(result.model_token).toBe(task.model_token);
 expect(result.launch.tools).toEqual(["Read"]);
 expect(result.launch.system).toBe(a.launch.system);
 expect(result.launch.model).toBe(a.launch.model);
 expect(result.launch.models).toEqual(a.launch.models);
 expect(result.launch.work_dir).toBe(a.launch.work_dir);
 expect(result.launch.environment_prompt).toBe("# Managed-agent environment");
 expect(result.launch.memory_catalog_prompt).toBe("<attached_memory_stores/>");

 expect(result.launch.tool_permissions).toEqual({ read: "allow", grep: "ask" });
 expect(calls).toHaveLength(2);
 expect(calls[0]!.headers.has("X-Worker-ID")).toBe(false);
 expect(calls[0]!.headers.has("X-Worker-Terminal-Events")).toBe(false);
 expect(await calls[0]!.json()).toEqual({});
 expect(new URL(calls[1]!.url).pathname).toBe(`/v2/sessions/${a.session_id}`);
});


test("registration copies a model effort and rejects an unknown level", async () => {
 const a = assignment();
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token};
 const apiFor = (modelEffort: unknown) => new OmaApi("http://oma.test", (async (url, init) => Response.json(
  new Request(url, init).method === "POST" ? {worker_epoch:String(a.worker_epoch)} : {session_context: {
   cwd:a.launch.work_dir, model:a.launch.model, runtime_tools:a.launch.tools, ...(modelEffort === undefined ? {} : { model_effort: modelEffort }),
  }},
 )) as typeof fetch);
 expect((await registerWorkerTask(apiFor("xhigh"), task)).launch.model_effort).toBe("xhigh");
 expect((await registerWorkerTask(apiFor(undefined), task)).launch.model_effort).toBeUndefined();
 expect((await registerWorkerTask(apiFor(1), task)).launch.model_effort).toBeUndefined();
 await expect(registerWorkerTask(apiFor("turbo"), task)).rejects.toThrow("Invalid model effort");
});

test("registration never widens missing or invalid tool allowlists", async () => {
 const a = assignment();
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token};
 for (const tools of ["Read", ["unknown"], [42], [], undefined]) {
  const api = new OmaApi("http://oma.test", (async (url, init) => Response.json(
   new Request(url, init).method === "POST" ? {worker_epoch:String(a.worker_epoch)} : {session_context: {
    cwd:a.launch.work_dir, model:a.launch.model, runtime_tools:tools,
   }},
  )) as typeof fetch);
  if (tools === undefined || Array.isArray(tools) && tools.length === 0)
   expect((await registerWorkerTask(api, task)).launch.tools).toEqual([]);
  else await expect(registerWorkerTask(api, task)).rejects.toThrow("Invalid launch tools");
 }
});

test("assignment rejects invalid launch tool permissions", () => {
 for (const permissions of [[], { read: "always_allow" }, null]) {
  const a = assignment();
  a.launch.tool_permissions = permissions as never;
  expect(() => validateAssignment(a)).toThrow("Invalid launch tool permissions");
 }
});

test("assignment rejects unknown launch tools", () => {
 const a = assignment();
 a.launch.tools = ["Read", "UnknownTool"];
 expect(() => validateAssignment(a)).toThrow("Invalid launch tools");
});

test("trace context ignores malformed and all-zero traceparent values", () => {
 for (const value of [undefined, null, "", "ff-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
  "00-00000000000000000000000000000000-0123456789abcdef-01", "00-0123456789abcdef0123456789abcdef-0000000000000000-01",
  "00-0123456789ABCDEF0123456789abcdef-0123456789abcdef-01", "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01-extra"]) expect(canonicalTraceParent(value)).toBeUndefined();
 const traceParent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01";
 expect(canonicalTraceParent(traceParent)).toBe(traceParent);
 expect(canonicalTraceParent("01-0123456789abcdef0123456789abcdef-0123456789abcdef-01-future")).toBe(traceParent);
});

test("claim without trace context sends no traceparent", async () => {
 const a = assignment();
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token};
 const calls: Request[] = [];
 const api = new OmaApi("http://oma.test", (async (url, init) => {
  const request = new Request(url, init); calls.push(request);
  return Response.json(request.method === "POST" ? {worker_epoch:String(a.worker_epoch)} : {session_context: {cwd:a.launch.work_dir, model:a.launch.model}});
 }) as typeof fetch);
 const result = await registerWorkerTask(api, task);
 expect(calls.some((call) => call.headers.has("traceparent"))).toBe(false);
 expect(result.trace_parent).toBeUndefined();
 expect(JSON.stringify(result.mcp_config)).not.toContain("traceparent");
});

test("claim trace context reaches registration and later session requests", async () => {
 const a = assignment();
 const traceParent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01";
 const task = {session_id:a.session_id, worker_epoch:a.worker_epoch, ingress_token:a.ingress_token, model_token:a.model_token, trace_parent:traceParent};
 const calls: Request[] = [];
 const api = new OmaApi("http://oma.test", (async (url, init) => {
  const request = new Request(url, init); calls.push(request);
  return Response.json(request.method === "POST" ? {worker_epoch:String(a.worker_epoch)} : {session_context: {cwd:a.launch.work_dir, model:a.launch.model}});
 }) as typeof fetch);
 const result = await registerWorkerTask(api, task);
 expect(calls.map((call) => call.headers.get("traceparent"))).toEqual([traceParent, traceParent]);
 expect(result.trace_parent).toBe(traceParent);
 expect(result.mcp_config).toEqual({});
 api.assignments.set(result.session_id, result);
 const client = createOmaCcrClient(api);
 await client.register(result.session_id, task.ingress_token);
 await client.register("unassigned", task.ingress_token);
 await api.requestResponse("/v1/messages", task.model_token, "POST", {});
 expect(calls[2]!.headers.get("traceparent")).toBe(traceParent);
 expect(calls.slice(3).map((call) => call.headers.has("traceparent"))).toEqual([false, false]);
});
