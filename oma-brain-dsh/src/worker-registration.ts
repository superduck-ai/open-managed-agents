import { validateAssignment, type Assignment } from "./assignment.ts";
import { HttpError, type OmaApi } from "./api.ts";
import { PermanentAdmissionError } from "./claim.ts";
import { canonicalTraceParent, traceHeaders } from "./observability/trace-context.ts";

export interface BrainTask {
  session_id: string;
  worker_epoch: number;
  ingress_token: string;
  model_token: string;
  trace_parent?: string;
}

export function validateBrainTask(value: unknown): asserts value is BrainTask {
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw new PermanentAdmissionError("Invalid task envelope");
  const task = value as Partial<BrainTask>;
  if (typeof task.session_id !== "string" || !task.session_id
    || typeof task.ingress_token !== "string" || !task.ingress_token
    || typeof task.model_token !== "string" || !task.model_token
    || typeof task.worker_epoch !== "number" || !Number.isSafeInteger(task.worker_epoch) || task.worker_epoch <= 0)
    throw new PermanentAdmissionError("Invalid task identity or credentials");
}

export async function registerWorkerTask(api: OmaApi, claimed: BrainTask, signal?: AbortSignal): Promise<Assignment> {
  const { trace_parent: claimedTraceParent, ...task } = claimed;
  const traceParent = canonicalTraceParent(claimedTraceParent);
  const id = encodeURIComponent(task.session_id);
  const trace = traceHeaders(traceParent);
  const registeredAt = Date.now();
  const registered = await api.request(`/v1/code/sessions/${id}/worker/register`,
    task.ingress_token, "POST", {}, trace, signal);
  if (Number(registered.worker_epoch) !== task.worker_epoch)
    throw new Error("Registered epoch does not match dispatched task");
  const response = await loadSessionContext(api, id, task.ingress_token, trace, signal);
  const context = response.session_context;
  if (!context || typeof context !== "object" || Array.isArray(context))
    throw new PermanentAdmissionError("Invalid session_context");
  const assignment: Assignment = {
    ...task,
    ...(traceParent ? { trace_parent: traceParent } : {}),
    observability_enabled: registered.observability_enabled === true,
    registered_at: registeredAt,
    ...(registered.trace_export && typeof registered.trace_export === "object"
      ? { trace_export: { content: (registered.trace_export as { content?: unknown }).content === true } } : {}),
    external_mcp_config: context.mcp_config,
    launch: {
      billing: context.billing,
      version: 2, models: context.models, model: context.model,
      ...(typeof context.model_effort === "string" ? { model_effort: context.model_effort } : {}),
      work_dir: context.cwd,
      system: context.system_prompt || context.custom_system_prompt || "",
      environment_prompt: context.append_system_prompt ?? "",
      memory_catalog_prompt: context.memory_catalog_prompt ?? "",
      skills: context.runtime_skills ?? [], subagents: context.subagents ?? undefined,
      tools: context.runtime_tools ?? [],
      tool_permissions: context.runtime_tool_permissions ?? undefined,
    },
    mcp_config: {},
  };
  try {
    validateAssignment(assignment);
  } catch (error) {
    throw new PermanentAdmissionError(error instanceof Error ? error.message : "Invalid assignment");
  }
  return assignment;
}

async function loadSessionContext(
  api: OmaApi,
  id: string,
  token: string,
  trace: Record<string, string>,
  signal?: AbortSignal,
) {
  try {
    return await api.request(`/v2/sessions/${id}`, token, "GET", undefined, trace, signal);
  } catch (error) {
    if (error instanceof HttpError && (error.status === 400 || error.status === 422))
      throw new PermanentAdmissionError(`Session context rejected with HTTP ${error.status}`);
    throw error;
  }
}
